package requestlog

import (
	"encoding/json"
	"math"

	"gorm.io/gorm"

	"gpt-load/internal/execution"
	"gpt-load/internal/platform/epochms"
	"gpt-load/internal/pricing"
	"gpt-load/internal/storage/models"
)

const credentialWindowReceiptLimit = 100_000

// CredentialWindowPricingSample describes the evidence, not a completeness claim.
// Partial receipts contribute their known cost and also count as uncertain attempts.
type CredentialWindowPricingSample struct {
	NanoUSD       int64
	PaidSamples   int64
	NoCharge      int64
	Uncertain     int64
	Incompatible  int64
	Auxiliary     bool
	BlockedReason string
}

func (service *Service) credentialWindowPricingSample(db *gorm.DB, input CredentialWindowUsageQuery, usage CredentialWindowUsage) (CredentialWindowPricingSample, error) {
	var sample CredentialWindowPricingSample
	if !usage.DataComplete || !service.requestLogWindowRetained(input.FromMS) {
		sample.BlockedReason = "usage_window_truncated"
		return sample, nil
	}
	if usage.RequestCount == 0 || usage.EstimatedCostNanoUSD == 0 {
		sample.BlockedReason = "small_sample"
		return sample, nil
	}
	var retained struct{ Requests, Forwarded, NanoUSD int64 }
	if err := db.Model(&models.RequestLog{}).Where("credential_id = ? AND completed_at_ms >= ? AND completed_at_ms < ? AND operation <> ?",
		input.CredentialID, input.FromMS, input.ToMS, string(execution.OperationWebSearch)).
		Select(`COUNT(*) AS requests, COALESCE(SUM(CASE WHEN attempt_count > 0 THEN 1 ELSE 0 END), 0) AS forwarded,
			COALESCE(SUM(estimated_cost_nano_usd), 0) AS nano_usd`).Find(&retained).Error; err != nil {
		return sample, err
	}
	if input.Source == CredentialWindowUsageSourceHourlyStats && (retained.Forwarded < usage.RequestCount || retained.NanoUSD < usage.EstimatedCostNanoUSD) {
		sample.BlockedReason = "usage_window_truncated"
		return sample, nil
	}
	var auxiliary []struct{ CredentialID uint }
	if err := db.Model(&models.AutoDecisionUsageStat{}).Select("credential_id").Where("credential_id = ? AND bucket_start_ms >= ? AND bucket_start_ms < ?",
		input.CredentialID, input.FromMS-input.FromMS%epochms.MillisecondsPerHour, input.ToMS).Limit(1).Find(&auxiliary).Error; err != nil {
		return sample, err
	}
	sample.Auxiliary = len(auxiliary) != 0

	// Attempts are scoped by the credential/time index, including retries later attributed
	// to another credential. Only receipt candidates leave the database as rows.
	attempts := func() *gorm.DB {
		return db.Table("request_log_attempts AS a").
			Where("a.credential_id = ? AND a.completed_at_ms >= ? AND a.completed_at_ms < ?", input.CredentialID, input.FromMS, input.ToMS)
	}
	var counts struct{ Attempts, NoCharge, Attributed int64 }
	if err := attempts().
		Joins(`LEFT JOIN request_logs l ON l.id = a.request_id AND l.credential_id = a.credential_id AND l.group_id = a.group_id AND l.attempt_count > 0
			AND l.completed_at_ms >= ? AND l.completed_at_ms < ? AND l.operation <> ?`, input.FromMS, input.ToMS, string(execution.OperationWebSearch)).
		Select(`COUNT(*) AS attempts, COUNT(DISTINCT l.id) AS attributed,
			COALESCE(SUM(CASE WHEN a.pricing_receipt IS NULL AND (
				a.dispatch_state IN ? OR (a.dispatch_state = 'maybe_sent' AND a.failure_origin = 'upstream' AND (
					a.rule_id IN ('upstream.host_error.rejected_before_processing', 'candidate.transient_capacity') OR
					(a.response_started = TRUE AND NOT a.committed AND (
						(a.status_code = 401 AND a.rule_id = 'auth.invalid_credential') OR
						(a.status_code = 429 AND a.error_code IN ('rate_limit_exceeded','usage_limit_reached','insufficient_quota')) OR
						(a.status_code = 400 AND a.error_code IN ('context_length_exceeded','invalid_parameter'))
					))
				))
			) THEN 1 ELSE 0 END), 0) AS no_charge`, []string{string(execution.DispatchNotSent), string(execution.DispatchLocal)}).
		Find(&counts).Error; err != nil {
		return sample, err
	}
	sample.NoCharge = counts.NoCharge + retained.Requests - retained.Forwarded
	sample.Uncertain = counts.Attempts - counts.NoCharge + retained.Forwarded - counts.Attributed

	var calls []struct {
		ID           string
		Cost         int64
		Receipt      models.JSON
		UsageState   string
		Completeness string
	}
	if err := attempts().Select(`a.request_id AS id, a.pricing_receipt AS receipt, l.estimated_cost_nano_usd AS cost,
		l.usage_state, l.pricing_completeness AS completeness`).
		Joins("JOIN request_logs l ON l.id = a.request_id AND l.credential_id = a.credential_id AND l.group_id = a.group_id AND l.attempt_count > 0").
		Where("l.completed_at_ms >= ? AND l.completed_at_ms < ? AND l.operation <> ? AND l.cost_state = ?",
			input.FromMS, input.ToMS, string(execution.OperationWebSearch), string(pricing.CostStatePriced)).
		Where("a.pricing_receipt IS NOT NULL").Limit(credentialWindowReceiptLimit + 1).Find(&calls).Error; err != nil {
		return sample, err
	}
	if len(calls) > credentialWindowReceiptLimit {
		sample.BlockedReason = "receipt_scan_limit"
		return sample, nil
	}
	occurrences := make(map[string]int, len(calls))
	for _, call := range calls {
		occurrences[call.ID]++
	}
	for _, call := range calls {
		var receipt pricing.Receipt
		if json.Unmarshal(call.Receipt, &receipt) != nil {
			continue
		}
		if receipt.Currency != "USD" || receipt.CodingCredit != nil ||
			receipt.PriceMultipliers != nil && (receipt.PriceMultipliers.Group != pricing.DefaultPriceMultiplier || receipt.PriceMultipliers.AccessKey != pricing.DefaultPriceMultiplier) ||
			receipt.BaseTotalNanoUSD != nil && *receipt.BaseTotalNanoUSD != call.Cost {
			sample.Incompatible++
			continue
		}
		if occurrences[call.ID] != 1 || receipt.PriceMultipliers == nil || receipt.TotalNanoUSD != call.Cost || call.Cost < 0 {
			continue
		}
		if call.Cost > math.MaxInt64-sample.NanoUSD {
			sample.BlockedReason = "invalid_estimate"
			return sample, nil
		}
		sample.NanoUSD += call.Cost
		if call.Cost > 0 {
			sample.PaidSamples++
		}
		if call.UsageState == "complete" && call.Completeness == string(pricing.CompletenessComplete) {
			sample.Uncertain--
		}
	}
	if sample.Incompatible != 0 {
		sample.BlockedReason = "incompatible_pricing"
	}
	if sample.NanoUSD > usage.EstimatedCostNanoUSD {
		sample.BlockedReason = "usage_window_truncated"
	}
	return sample, nil
}
