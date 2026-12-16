package requestlog

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpt-load/internal/execution"
	"gpt-load/internal/pricing"
	"gpt-load/internal/storage/models"
	"gpt-load/internal/telemetry"
	"gpt-load/internal/usage"
)

func TestQueryCredentialWindowUsageRequiresUnadjustedUSD(t *testing.T) {
	db := openRequestLogQueryDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	encode := func(multiplier pricing.PriceMultiplier) models.JSON {
		encoded, err := json.Marshal(pricing.Receipt{SchemaVersion: 5, Currency: "USD", TotalNanoUSD: 200,
			PriceMultipliers: &pricing.PriceMultipliers{Group: pricing.DefaultPriceMultiplier, AccessKey: multiplier}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	for index := range 10 {
		id := fmt.Sprintf("00000000-0000-4000-8000-000000000%03d", index)
		row := requestLogWindowRow(id, 31, now.Add(-30*time.Minute), 100)
		row.EstimatedCostNanoUSD = 200
		row.AttemptCount = 1
		createRequestLogQueryRow(t, db, row)
		attempt := models.RequestLogAttempt{RequestID: id, Sequence: 1, CompletedAtMS: row.CompletedAtMS - 25,
			GroupID: row.GroupID, ChannelID: row.ChannelID, CredentialID: row.CredentialID,
			DispatchState: string(execution.DispatchMaybeSent), FailureCategory: "ok", Action: "terminate", PricingReceipt: encode(pricing.DefaultPriceMultiplier)}
		if err := db.Create(&attempt).Error; err != nil {
			t.Fatal(err)
		}
	}
	query := CredentialWindowUsageQuery{CredentialID: 31, FromMS: now.Add(-time.Hour).UnixMilli(),
		ToMS: now.UnixMilli(), Source: CredentialWindowUsageSourceRequestLogs, RequireUnadjustedUSD: true}
	first, err := service.QueryCredentialWindowUsage(t.Context(), query)
	if err != nil || !first.DataComplete || first.PricingSample.NanoUSD != 2_000 || first.PricingSample.PaidSamples != 10 || first.PricingSample.Uncertain != 0 {
		t.Fatalf("compatible receipts: %#v, %v", first, err)
	}
	if err := db.Model(&models.RequestLogAttempt{}).Where("request_id = ?", "00000000-0000-4000-8000-000000000000").
		Update("pricing_receipt", encode(pricing.DefaultPriceMultiplier*2)).Error; err != nil {
		t.Fatal(err)
	}
	changed, err := service.QueryCredentialWindowUsage(t.Context(), query)
	if err != nil || changed.PricingSample.BlockedReason != "incompatible_pricing" || changed.PricingSample.NanoUSD != 1_800 {
		t.Fatalf("adjusted receipt must reject the window: %#v, %v", changed, err)
	}
	if err := db.Model(&models.RequestLog{}).Where("id = ?", "00000000-0000-4000-8000-000000000001").
		Update("usage_state", string(usage.StatePartial)).Error; err != nil {
		t.Fatal(err)
	}
	incomplete, err := service.QueryCredentialWindowUsage(t.Context(), query)
	if err != nil || incomplete.PartialCount != 1 || incomplete.PricingSample.Uncertain != 2 || incomplete.PricingSample.NanoUSD != 1_800 {
		t.Fatalf("partial usage must remain visible without discarding its validated charge: %#v, %v", incomplete, err)
	}
	query.RequireUnadjustedUSD = false
	unchanged, err := service.QueryCredentialWindowUsage(t.Context(), query)
	if err != nil || !unchanged.DataComplete || unchanged.EstimatedCostNanoUSD != first.EstimatedCostNanoUSD {
		t.Fatalf("ordinary aggregate changed: %#v, %v", unchanged, err)
	}
}

func TestCredentialWindowPricingSampleSeparatesChargesFromUncertainAttempts(t *testing.T) {
	db := openRequestLogQueryDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 12, 30, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	const credential = 31
	receipt, err := json.Marshal(pricing.Receipt{SchemaVersion: 5, Currency: "USD", TotalNanoUSD: 100,
		PriceMultipliers: &pricing.PriceMultipliers{Group: pricing.DefaultPriceMultiplier, AccessKey: pricing.DefaultPriceMultiplier}})
	if err != nil {
		t.Fatal(err)
	}
	const standardCalls, localRejections = 8182, 2109
	logs := make([]models.RequestLog, 0, standardCalls+localRejections+10)
	attempts := make([]models.RequestLogAttempt, 0, cap(logs))
	add := func(status string, statusCode int, dispatch, code string, charged, billableUsage bool) {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(logs)+1)
		row := requestLogWindowRow(id, credential, now.Add(-time.Hour), 100)
		row.AttemptCount, row.Status, row.StatusCode = 1, status, statusCode
		attempt := models.RequestLogAttempt{RequestID: id, Sequence: 1, CompletedAtMS: row.CompletedAtMS - 1,
			GroupID: row.GroupID, ChannelID: row.ChannelID, CredentialID: row.CredentialID, DispatchState: dispatch,
			StatusCode: statusCode, ResponseStarted: dispatch == string(execution.DispatchMaybeSent),
			FailureCategory: "ok", FailureOrigin: "upstream", Action: "terminate", ErrorCode: code}
		if charged {
			row.EstimatedCostNanoUSD = 100
			attempt.PricingReceipt = models.JSON(receipt)
			if status != "success" {
				row.UsageState, row.PricingCompleteness = string(usage.StatePartial), string(pricing.CompletenessPartial)
			}
		} else {
			row.UsageState, row.CostState, row.PricingCompleteness = "not_applicable", "not_applicable", "not_applicable"
			if billableUsage {
				row.UsageState, row.CostState, row.PricingCompleteness = "missing", "unpriced", "unavailable"
			}
		}
		logs = append(logs, row)
		attempts = append(attempts, attempt)
	}
	for range standardCalls {
		add("success", 200, "maybe_sent", "", true, true)
	}
	for range localRejections {
		add("error", 400, "not_sent", "upstream_protocol_error", false, false)
	}
	add("error", 400, "maybe_sent", "invalid_parameter", false, false)
	add("error", 400, "maybe_sent", "upstream_error", false, false)
	add("error", 400, "maybe_sent", "invalid_parameter", true, true)
	add("canceled", 200, "maybe_sent", "client_canceled", false, true)
	add("incomplete", 200, "maybe_sent", "upstream_stream_terminated", false, true)
	add("canceled", 200, "maybe_sent", "client_canceled", true, true)
	logs[len(logs)-1].CredentialID = credential + 1
	attempts[len(attempts)-1].PricingReceipt = nil
	for _, create := range []any{logs, attempts} {
		if err := db.CreateInBatches(create, 100).Error; err != nil {
			t.Fatal(err)
		}
	}
	query := CredentialWindowUsageQuery{CredentialID: credential, FromMS: now.Add(-2 * time.Hour).UnixMilli(),
		ToMS: now.UnixMilli(), Source: CredentialWindowUsageSourceRequestLogs, RequireUnadjustedUSD: true}
	got, err := service.QueryCredentialWindowUsage(t.Context(), query)
	want := CredentialWindowPricingSample{NanoUSD: (standardCalls + 1) * 100, PaidSamples: standardCalls + 1,
		NoCharge: localRejections + 1, Uncertain: 5}
	if err != nil || got.PricingSample != want {
		t.Fatalf("sample = %+v, err = %v; want %+v", got.PricingSample, err, want)
	}
	var bucketStats struct{ Bucket int64 }
	if err := db.Model(&models.RequestLog{}).Select("MAX(completed_at_ms) - MAX(completed_at_ms) % 3600000 AS bucket").Find(&bucketStats).Error; err != nil {
		t.Fatal(err)
	}
	stat := models.UsageStat{CredentialID: credential, GroupID: logs[0].GroupID, Model: logs[0].UpstreamModel, BucketStartMS: bucketStats.Bucket,
		RequestCount: int64(len(logs)), SuccessCount: standardCalls, FailureCount: int64(len(logs)) - standardCalls,
		EstimatedCostNanoUSD: want.NanoUSD}
	if err := db.Create(&stat).Error; err != nil {
		t.Fatal(err)
	}
	hourly := query
	hourly.Source = CredentialWindowUsageSourceHourlyStats
	got, err = service.QueryCredentialWindowUsage(t.Context(), hourly)
	if err != nil || got.PricingSample.BlockedReason != "usage_window_truncated" {
		t.Fatalf("hourly and raw coverage mismatch = %+v, err = %v", got.PricingSample, err)
	}
	query.FromMS = now.Add(-365 * 24 * time.Hour).UnixMilli()
	got, err = service.QueryCredentialWindowUsage(t.Context(), query)
	if err != nil || got.PricingSample.BlockedReason != "usage_window_truncated" {
		t.Fatalf("truncated sample = %+v, err = %v", got.PricingSample, err)
	}
}

func TestQueryCredentialWindowUsageUsesExactRequestLogsForShortWindow(t *testing.T) {
	db := openRequestLogQueryDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	credentialID := uint(31)
	inside := requestLogWindowRow("00000000-0000-4000-8000-000000000731", credentialID, now.Add(-2*time.Hour), 11)
	inside.CacheReadTokens = 7
	inside.OutputTokens = 5
	inside.EstimatedCostNanoUSD = 19
	partial := requestLogWindowRow("00000000-0000-4000-8000-000000000732", credentialID, now.Add(-time.Hour), 13)
	partial.UsageState = string(usage.StatePartial)
	partial.CostState = string(pricing.CostStateUnpriced)
	partial.PricingCompleteness = string(pricing.CompletenessUnavailable)
	otherCredential := requestLogWindowRow("00000000-0000-4000-8000-000000000733", credentialID+1, now.Add(-time.Hour), 100)
	outside := requestLogWindowRow("00000000-0000-4000-8000-000000000734", credentialID, now.Add(-6*time.Hour), 200)
	for _, row := range []models.RequestLog{inside, partial, otherCredential, outside} {
		createRequestLogQueryRow(t, db, row)
	}

	result, err := service.QueryCredentialWindowUsage(t.Context(), CredentialWindowUsageQuery{
		CredentialID: credentialID,
		FromMS:       now.Add(-5 * time.Hour).UnixMilli(),
		ToMS:         now.UnixMilli(),
		Source:       CredentialWindowUsageSourceRequestLogs,
	})
	if err != nil {
		t.Fatalf("QueryCredentialWindowUsage() error = %v", err)
	}
	if result.Source != CredentialWindowUsageSourceRequestLogs || !result.DataComplete ||
		result.RequestCount != 2 || result.UncachedInputTokens != 24 ||
		result.CacheReadTokens != 7 || result.OutputTokens != 10 ||
		result.EstimatedCostNanoUSD != 19 || result.PartialCount != 1 ||
		result.UnpricedRequestCount != 1 || result.LastUsedAtMS == nil ||
		*result.LastUsedAtMS != partial.CompletedAtMS {
		t.Fatalf("exact window usage = %#v", result)
	}
}

func TestQueryCredentialWindowUsageUsesHourlyStatsForLongWindow(t *testing.T) {
	db := openRequestLogQueryDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 12, 25, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	credentialID := uint(41)
	first := usageStat(now.Add(-7*24*time.Hour).Truncate(time.Hour), 17, "codex-a", 2)
	first.CredentialID = credentialID
	last := usageStat(now.Add(-time.Hour).Truncate(time.Hour), 17, "codex-b", 3)
	last.CredentialID = credentialID
	other := usageStat(now.Add(-time.Hour).Truncate(time.Hour), 17, "codex-c", 100)
	other.CredentialID = credentialID + 1
	createUsageStats(t, db, first, last, other)

	from := now.Add(-7 * 24 * time.Hour).Add(10 * time.Minute)
	boundary := requestLogWindowRow(
		"00000000-0000-4000-8000-000000000735",
		credentialID,
		from.Add(5*time.Minute),
		40,
	)
	createRequestLogQueryRow(t, db, boundary)
	result, err := service.QueryCredentialWindowUsage(t.Context(), CredentialWindowUsageQuery{
		CredentialID: credentialID,
		FromMS:       from.UnixMilli(),
		ToMS:         now.UnixMilli(),
		Source:       CredentialWindowUsageSourceHourlyStats,
	})
	if err != nil {
		t.Fatalf("QueryCredentialWindowUsage() error = %v", err)
	}
	if result.Source != CredentialWindowUsageSourceHourlyStats || !result.DataComplete ||
		result.RequestCount != 4 || result.UncachedInputTokens != 70 ||
		result.EstimatedCostNanoUSD != 300_000_000 || result.LastUsedAtMS == nil ||
		*result.LastUsedAtMS != last.BucketStartMS {
		t.Fatalf("hourly window usage = %#v", result)
	}
}

func TestQueryCredentialWindowUsageUsesExactRequestLogsForBothBoundaries(t *testing.T) {
	db := openRequestLogQueryDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 14, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	credentialID := uint(42)
	from := time.Date(2026, time.August, 14, 10, 10, 0, 0, time.UTC)
	to := time.Date(2026, time.August, 14, 12, 25, 0, 0, time.UTC)

	fullHour := usageStat(time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC), 17, "codex-a", 2)
	fullHour.CredentialID = credentialID
	endingHour := usageStat(time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC), 17, "codex-a", 100)
	endingHour.CredentialID = credentialID
	createUsageStats(t, db, fullHour, endingHour)

	startBoundary := requestLogWindowRow(
		"00000000-0000-4000-8000-000000000741",
		credentialID,
		from.Add(10*time.Minute),
		11,
	)
	endBoundary := requestLogWindowRow(
		"00000000-0000-4000-8000-000000000742",
		credentialID,
		to.Add(-5*time.Minute),
		13,
	)
	afterWindow := requestLogWindowRow(
		"00000000-0000-4000-8000-000000000743",
		credentialID,
		to.Add(5*time.Minute),
		1_000,
	)
	for _, row := range []models.RequestLog{startBoundary, endBoundary, afterWindow} {
		createRequestLogQueryRow(t, db, row)
	}

	result, err := service.QueryCredentialWindowUsage(t.Context(), CredentialWindowUsageQuery{
		CredentialID: credentialID,
		FromMS:       from.UnixMilli(),
		ToMS:         to.UnixMilli(),
		Source:       CredentialWindowUsageSourceHourlyStats,
	})
	if err != nil {
		t.Fatalf("QueryCredentialWindowUsage() error = %v", err)
	}
	if !result.DataComplete || result.RequestCount != 4 || result.UncachedInputTokens != 44 ||
		result.OutputTokens != 14 || result.LastUsedAtMS == nil ||
		*result.LastUsedAtMS != endBoundary.CompletedAtMS {
		t.Fatalf("exact boundary usage = %#v", result)
	}
}

func TestQueryCredentialWindowUsageTreatsLongTermHourlyStatsAsRetained(t *testing.T) {
	db := openRequestLogQueryDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	credentialID := uint(43)
	from := now.Add(-40 * 24 * time.Hour)
	row := usageStat(from, 17, "codex-long-term", 2)
	row.CredentialID = credentialID
	createUsageStats(t, db, row)

	result, err := service.QueryCredentialWindowUsage(t.Context(), CredentialWindowUsageQuery{
		CredentialID: credentialID,
		FromMS:       from.UnixMilli(),
		ToMS:         now.UnixMilli(),
		Source:       CredentialWindowUsageSourceHourlyStats,
	})
	if err != nil {
		t.Fatalf("QueryCredentialWindowUsage() error = %v", err)
	}
	if !result.DataComplete || result.RequestCount != 2 || result.UncachedInputTokens != 20 {
		t.Fatalf("long-term hourly usage = %#v", result)
	}
}

func TestQueryCredentialWindowUsageUsesOneReadSnapshot(t *testing.T) {
	db, dsn := openRequestLogFileDB(t)
	service := newRequestLogTestService(db)
	now := time.Date(2026, time.August, 14, 12, 25, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	credentialID := uint(42)
	from := now.Add(-5 * time.Hour)
	hourly := usageStat(from.Add(time.Hour).Truncate(time.Hour), 17, "codex-a", 1)
	hourly.CredentialID = credentialID
	createUsageStats(t, db, hourly)

	writerDB, closeWriter := openUsageQueryWriterDB(t, dsn)
	defer closeWriter()
	inserted := false
	const callbackName = "test:credential_window_usage_snapshot_insert"
	if err := db.Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		if inserted || tx.Statement.Table != "usage_stats" {
			return
		}
		inserted = true
		lateBoundary := requestLogWindowRow(
			"00000000-0000-4000-8000-000000000736",
			credentialID,
			from.Add(5*time.Minute),
			40,
		)
		if err := writerDB.Create(&lateBoundary).Error; err != nil {
			t.Errorf("insert concurrent RequestLog: %v", err)
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Query().Remove(callbackName); err != nil {
			t.Errorf("remove query callback: %v", err)
		}
	})

	result, err := service.QueryCredentialWindowUsage(t.Context(), CredentialWindowUsageQuery{
		CredentialID: credentialID,
		FromMS:       from.UnixMilli(),
		ToMS:         now.UnixMilli(),
		Source:       CredentialWindowUsageSourceHourlyStats,
	})
	if err != nil {
		t.Fatalf("QueryCredentialWindowUsage() error = %v", err)
	}
	if !inserted || result.RequestCount != 1 {
		t.Fatalf("window usage did not retain one snapshot: inserted=%t result=%#v", inserted, result)
	}
}

func requestLogWindowRow(id string, credentialID uint, completedAt time.Time, input int64) models.RequestLog {
	return models.RequestLog{
		ID: id, CompletedAtMS: completedAt.UnixMilli(), AccessKeyID: 1, GroupID: 17,
		ChannelID: "codex", CredentialID: credentialID, Protocol: "anthropic", ClientModel: "codex-a",
		UpstreamModel: "codex-a", Status: string(telemetry.RequestStatusSuccess), StatusCode: 200,
		DurationMs: 1, UncachedInputTokens: input, OutputTokens: 5,
		UsageState: string(usage.StateComplete), CostState: string(pricing.CostStatePriced),
		PricingCompleteness: string(pricing.CompletenessComplete),
	}
}
