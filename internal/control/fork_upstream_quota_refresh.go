package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpt-load/internal/accessquota"
	app_errors "gpt-load/internal/platform/errors"
	"gpt-load/internal/platform/response"
	"gpt-load/internal/pricing"
	"gpt-load/internal/state"
	stateloader "gpt-load/internal/state/loader"
	"gpt-load/internal/storage/models"
	"strconv"
)

const (
	upstreamQuotaRefreshInterval = 10 * time.Minute
	upstreamQuotaFreshness       = 20 * time.Minute
	upstreamQuotaCacheKey        = models.InternalSystemSettingPrefix + "fork_upstream_quota_budgets"
)

type UpstreamQuotaStatus struct {
	Status       string                             `json:"status"`
	ObservedAtMS int64                              `json:"observed_at_ms,omitempty"`
	UpdatedAtMS  int64                              `json:"updated_at_ms,omitempty"`
	Estimated    bool                               `json:"estimated"`
	Evidence     accessquota.UpstreamBudgetEvidence `json:"evidence,omitzero"`
}

func upstreamQuotaStatus(view *accessquota.UpstreamView) *UpstreamQuotaStatus {
	if view == nil {
		return nil
	}
	return &UpstreamQuotaStatus{Status: view.Status, ObservedAtMS: view.ObservedAtMS, UpdatedAtMS: view.UpdatedAtMS, Estimated: view.Estimated, Evidence: view.Evidence}
}

type upstreamQuotaSample struct {
	observation  CredentialObservationResponse
	window       ObservationQuotaWindow
	version      uint64
	startMS      int64
	endMS        int64
	observedAtMS int64
}

func upstreamQuotaWindow(row models.CredentialObservation, credential models.Credential, source accessquota.UpstreamSource, nowMS int64) (upstreamQuotaSample, string) {
	if row.CredentialID != credential.ID || row.IdentityFingerprint != credential.IdentityFingerprint || row.ObservedAtMS == nil {
		return upstreamQuotaSample{}, "missing_observation"
	}
	if row.State != models.CredentialObservationFresh || row.LastErrorCode != "" && row.LastErrorCode != "observation_partial" {
		return upstreamQuotaSample{}, "stale_observation"
	}
	var stored credentialObservationSnapshotRecord
	if json.Unmarshal(row.SnapshotJSON, &stored) != nil {
		return upstreamQuotaSample{}, "missing_observation"
	}
	var sample upstreamQuotaSample
	for index, window := range stored.QuotaWindows {
		if window.SourceID != source.SourceID || window.WindowSeconds == nil || *window.WindowSeconds != source.PeriodSeconds {
			continue
		}
		// Named account windows can move between the provider's primary and
		// secondary display slots. Match their stable source and period, just
		// as reset detection does. Unnamed and credit windows retain exact IDs.
		if window.ID != source.WindowID && (source.SourceID == "" || window.Scope != "account" || len(window.ModelIDs) != 0) {
			continue
		}
		if sample.observedAtMS != 0 {
			return upstreamQuotaSample{}, "ambiguous_window"
		}
		observedMS := *row.ObservedAtMS
		if len(stored.QuotaWindowObservedAtMS) != 0 {
			if index >= len(stored.QuotaWindowObservedAtMS) {
				return upstreamQuotaSample{}, "partial_observation"
			}
			times := stored.QuotaWindowObservedAtMS[index]
			if times.Usage != times.State || times.Usage != times.Reset {
				return upstreamQuotaSample{}, "partial_observation"
			}
			observedMS = times.Usage
		} else if row.LastAttemptAtMS == nil || observedMS < *row.LastAttemptAtMS {
			return upstreamQuotaSample{}, "partial_observation"
		}
		if row.LastErrorCode == "observation_partial" && (len(stored.QuotaWindowObservedAtMS) == 0 || row.LastAttemptAtMS == nil || observedMS < *row.LastAttemptAtMS) {
			return upstreamQuotaSample{}, "partial_observation"
		}
		if observedMS <= 0 || observedMS > nowMS || nowMS-observedMS > upstreamQuotaFreshness.Milliseconds() {
			return upstreamQuotaSample{}, "stale_observation"
		}
		start, _, ok := forkAccountCycleBounds(window, observedMS, nowMS)
		if !ok {
			return upstreamQuotaSample{}, "awaiting_window"
		}
		if !(window.Scope == "account" && window.Unit == "percent" &&
			(source.PeriodSeconds == 18000 || source.PeriodSeconds == 604800) ||
			(window.Scope == "account" || window.Scope == "credits") && window.Unit == "usd" && source.Unit == "usd") {
			return upstreamQuotaSample{}, "incompatible_window"
		}
		storedCopy := stored.CredentialObservationSnapshot
		storedCopy.QuotaWindows = []ObservationQuotaWindow{window}
		sample = upstreamQuotaSample{window: window, startMS: start, endMS: *window.ResetAtMS, observedAtMS: observedMS, version: row.ObservationVersion,
			observation: CredentialObservationResponse{State: string(row.State), Snapshot: &storedCopy, ObservedAtMS: &observedMS, LastAttemptAtMS: row.LastAttemptAtMS}}
	}
	if sample.observedAtMS == 0 {
		return sample, "unsupported_window"
	}
	return sample, ""
}

func upstreamQuotaSources(snapshot *state.ConfigSnapshot) map[accessquota.UpstreamSource]int64 {
	sources := make(map[accessquota.UpstreamSource]int64)
	if snapshot != nil {
		for _, key := range snapshot.AccessKeysByID {
			for _, rule := range key.CostLimitRules {
				if rule.Upstream.Enabled() {
					sources[rule.Upstream.Source] += rule.Upstream.SharePPM
				}
			}
		}
	}
	return sources
}

type upstreamQuotaCacheEntry struct {
	Source accessquota.UpstreamSource `json:"source"`
	Budget accessquota.UpstreamBudget `json:"budget"`
}

func (s *Service) restoreUpstreamQuotas(ctx context.Context) error {
	sources := upstreamQuotaSources(s.manager.Current())
	if s.accessQuota == nil || len(sources) == 0 {
		return nil
	}
	var entries []upstreamQuotaCacheEntry
	var rows []models.SystemSetting
	if err := s.db.WithContext(ctx).Where(&models.SystemSetting{Key: upstreamQuotaCacheKey}).Find(&rows).Error; err != nil || len(rows) == 0 {
		return err
	}
	if err := json.Unmarshal([]byte(rows[0].Value), &entries); err != nil {
		return err
	}
	nowMS := s.now().UnixMilli()
	budgets := make(map[accessquota.UpstreamSource]accessquota.UpstreamBudget)
	for _, entry := range entries {
		budget := entry.Budget
		if _, configured := sources[entry.Source]; configured && budget.TotalNanoUSD >= 0 &&
			budget.StartedAtMS > 0 && budget.EndsAtMS-budget.StartedAtMS == entry.Source.PeriodSeconds*1000 &&
			budget.StartedAtMS <= budget.ObservedAtMS && budget.ObservedAtMS <= budget.UpdatedAtMS && budget.UpdatedAtMS <= nowMS {
			if !budget.Suspended && budget.TotalNanoUSD > 0 && !budget.Exhausted {
				if budget.Status != "historical_reference" {
					budget.Status = "last_trusted"
				}
			}
			budgets[entry.Source] = budget
		}
	}
	s.accessQuota.PublishUpstreamBudgets(budgets)
	return nil
}

func (s *Service) RunUpstreamQuotaRefresh(ctx context.Context) {
	ticker := time.NewTicker(upstreamQuotaRefreshInterval)
	defer ticker.Stop()
	for {
		cycle, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := s.refreshUpstreamQuotas(cycle); err != nil && ctx.Err() == nil {
			logrus.WithField("event", "control.upstream_quota_refresh_failed").Warn("upstream quota budgets not refreshed")
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) refreshUpstreamQuotas(ctx context.Context) error {
	_, err := s.refreshUpstreamQuotasForTarget(ctx, observationFlightKey{})
	return err
}

func (s *Service) refreshUpstreamQuotasForTarget(ctx context.Context, target observationFlightKey) (bool, error) {
	if s.accessQuota == nil {
		return false, nil
	}
	select {
	case s.upstreamQuotaRefreshGate <- struct{}{}:
		defer func() { <-s.upstreamQuotaRefreshGate }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		refreshed, retry, err := s.recalculateUpstreamQuotas(ctx, target)
		if !retry || target.credentialID == 0 {
			return refreshed, err
		}
	}
}

func (s *Service) recalculateUpstreamQuotas(ctx context.Context, target observationFlightKey) (bool, bool, error) {
	snapshot := s.manager.Current()
	sources := upstreamQuotaSources(snapshot)
	now := s.now()
	previous := s.accessQuota.UpstreamBudgets()
	budgets := make(map[accessquota.UpstreamSource]accessquota.UpstreamBudget, len(sources))
	refreshed := false
	for source := range sources {
		if target.credentialID != 0 && (source.CredentialID != target.credentialID || source.GroupID != target.groupID) {
			if budget, ok := previous[source]; ok {
				budgets[source] = budget
			}
			continue
		}
		refreshed = true
		budget, err := s.evaluateUpstreamBudget(ctx, source, previous[source], now)
		if err != nil {
			return false, false, err
		}
		budgets[source] = budget
	}
	if target.credentialID != 0 && !refreshed {
		return false, false, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.manager.Current() != snapshot || !maps.Equal(previous, s.accessQuota.UpstreamBudgets()) {
		return false, true, nil
	}
	if maps.Equal(previous, budgets) {
		return refreshed, false, nil
	}
	for source, budget := range budgets {
		if budget.ObservedAtMS == 0 || budget.ObservationVersion == previous[source].ObservationVersion && budget.ObservedAtMS == previous[source].ObservedAtMS {
			continue
		}
		var observation models.CredentialObservation
		if err := s.db.WithContext(ctx).Where("credential_id = ?", source.CredentialID).Find(&observation).Error; err != nil {
			return false, false, err
		}
		var credential models.Credential
		if err := s.db.WithContext(ctx).Select("id", "identity_fingerprint").Where("id = ?", source.CredentialID).Find(&credential).Error; err != nil {
			return false, false, err
		}
		checkedAtMS := s.now().UnixMilli()
		sample, status := upstreamQuotaWindow(observation, credential, source, checkedAtMS)
		aligned := status == "" && (sample.endMS == budget.EndsAtMS || upstreamQuotaSameActiveAnchor(budget, sample, checkedAtMS))
		overlappingReset, err := upstreamBudgetResetPending(s.db.WithContext(ctx), source, budget.ObservedAtMS)
		if err != nil {
			return false, false, err
		}
		if !budget.Suspended && budget.TotalNanoUSD == 0 && !budget.Exhausted && aligned &&
			sample.observedAtMS >= budget.ObservedAtMS && !overlappingReset {
			continue
		}
		if !aligned || sample.version != budget.ObservationVersion || sample.observedAtMS != budget.ObservedAtMS || overlappingReset {
			if target.credentialID != 0 {
				return false, true, nil
			}
			budgets[source] = previous[source]
		}
	}
	if err := saveUpstreamQuotaBudgets(s.db.WithContext(ctx), budgets); err != nil {
		return false, false, err
	}
	s.accessQuota.PublishUpstreamBudgets(budgets)
	return refreshed, false, nil
}

// The quota refresh and reset writers all hold writeMu. Resets pass their
// existing transaction so the shared window and the key checkpoint commit together.
func saveUpstreamQuotaBudgets(db *gorm.DB, budgets map[accessquota.UpstreamSource]accessquota.UpstreamBudget) error {
	entries := make([]upstreamQuotaCacheEntry, 0, len(budgets))
	for source, budget := range budgets {
		if budget.ObservedAtMS > 0 {
			entries = append(entries, upstreamQuotaCacheEntry{Source: source, Budget: budget})
		}
	}
	slices.SortFunc(entries, func(left, right upstreamQuotaCacheEntry) int {
		if left.Source.CredentialID != right.Source.CredentialID {
			if left.Source.CredentialID < right.Source.CredentialID {
				return -1
			}
			return 1
		}
		if left.Source.PeriodSeconds < right.Source.PeriodSeconds {
			return -1
		}
		if left.Source.PeriodSeconds > right.Source.PeriodSeconds {
			return 1
		}
		return 0
	})
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at_ms"})}).
		Create(&models.SystemSetting{Key: upstreamQuotaCacheKey, Value: string(raw)}).Error
}

func upstreamBudgetResetPending(db *gorm.DB, source accessquota.UpstreamSource, observedAtMS int64) (bool, error) {
	var count int64
	err := db.Model(&models.CredentialResetOperation{}).
		Where("group_id = ? AND credential_id = ? AND (state = ? OR (state IN ? AND updated_at_ms >= ?))",
			source.GroupID, source.CredentialID, models.CredentialResetOperationPrepared,
			[]models.CredentialResetOperationState{models.CredentialResetOperationSucceeded, models.CredentialResetOperationOutcomeUnknown}, observedAtMS).
		Count(&count).Error
	return count != 0, err
}

func (s *Service) evaluateUpstreamBudget(ctx context.Context, source accessquota.UpstreamSource, old accessquota.UpstreamBudget, now time.Time) (accessquota.UpstreamBudget, error) {
	var credential models.Credential
	var observations []models.CredentialObservation
	var resets []models.CredentialResetOperation
	var pending int64
	err := s.withReadSnapshot(ctx, func(tx *gorm.DB) error {
		if err := tx.Preload("Group").Where("id = ? AND group_id = ?", source.CredentialID, source.GroupID).Find(&credential).Error; err != nil || credential.ID == 0 {
			return err
		}
		if err := tx.Where("credential_id = ?", credential.ID).Find(&observations).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.CredentialResetOperation{}).
			Where("group_id = ? AND credential_id = ? AND state = ?", source.GroupID, source.CredentialID, models.CredentialResetOperationPrepared).
			Count(&pending).Error; err != nil {
			return err
		}
		return tx.Select("state", "updated_at_ms").Where("group_id = ? AND credential_id = ? AND state IN ?", source.GroupID, source.CredentialID,
			[]models.CredentialResetOperationState{models.CredentialResetOperationOutcomeUnknown, models.CredentialResetOperationSucceeded}).
			Order("updated_at_ms DESC").Limit(1).Find(&resets).Error
	})
	if err != nil {
		return old, err
	}
	nowMS := now.UnixMilli()
	fallback := func(status string) accessquota.UpstreamBudget {
		return upstreamQuotaFallback(old, nowMS, status)
	}
	group := credential.Group
	if group == nil || !upstreamQuotaSourceMatches(source, credential, *group) || !s.supportsCredentialObservation(*group) {
		old.Status, old.Suspended = "source_unavailable", true
		return old, nil
	}
	if len(observations) == 0 {
		return fallback("missing_observation"), nil
	}
	observation := observations[0]
	sample, status := upstreamQuotaWindow(observation, credential, source, nowMS)
	if pending != 0 || len(resets) != 0 && sample.observedAtMS <= resets[0].UpdatedAtMS {
		return fallback("reset_pending"), nil
	}
	if status != "" {
		return fallback(status), nil
	}
	earlyUntrusted := source.Unit == "usd" && sample.window.Unit == "percent" && sample.window.Utilization != nil && *sample.window.Utilization < .10 && old.TotalNanoUSD > 0 && trustedUpstreamCapacity(old) == 0
	if old.ObservedAtMS > sample.observedAtMS || !earlyUntrusted && old.ObservedAtMS == sample.observedAtMS && old.ObservationVersion == sample.version && !old.Suspended && (old.TotalNanoUSD > 0 || old.Exhausted) {
		if nowMS < old.EndsAtMS {
			return old, nil
		}
		return fallback("no_new_observation"), nil
	}
	sameWindow := sample.endMS == old.EndsAtMS || upstreamQuotaSameActiveAnchor(old, sample, nowMS)
	if old.EndsAtMS != 0 && !sameWindow && sample.startMS < old.EndsAtMS && !upstreamQuotaCanReplaceUntrustedAnchor(old, sample) {
		return fallback("overlapping_window"), nil
	}
	current := newUpstreamQuotaAnchor(sample, nowMS)
	if source.Unit == "usd" && sample.window.Unit == "percent" {
		current.ReferenceNanoUSD = trustedUpstreamCapacity(old)
	}
	if sameWindow {
		current.StartedAtMS, current.EndsAtMS = old.StartedAtMS, old.EndsAtMS
	}
	if upstreamQuotaExhausted(sample.window) {
		current.Exhausted, current.Status = true, "upstream_exhausted"
		if sameWindow && !old.Suspended {
			current.TotalNanoUSD, current.Estimated, current.Evidence = old.TotalNanoUSD, old.Estimated, old.Evidence
		}
		return current, nil
	}
	if sameWindow {
		old.Exhausted = false
	}
	insufficient := func(status string) accessquota.UpstreamBudget {
		if sameWindow && old.TotalNanoUSD > 0 && !old.Suspended {
			return upstreamQuotaFallback(old, nowMS, status)
		}
		if current.ReferenceNanoUSD > 0 {
			return useUpstreamCapacityReference(current)
		}
		current.Status = status
		if old.ObservedAtMS == sample.observedAtMS && old.ObservationVersion == sample.version {
			current.UpdatedAtMS = old.UpdatedAtMS
		}
		if old.TotalNanoUSD == 0 && old == current {
			return old
		}
		return current
	}
	if source.Unit == "usd" && sample.window.Unit == "percent" && sample.window.Utilization != nil && *sample.window.Utilization >= 0 && *sample.window.Utilization < 0.10 {
		return useUpstreamCapacityReference(current), nil
	}
	if sample.window.Unit == "percent" && sample.window.Utilization == nil {
		return insufficient("no_utilization"), nil
	}
	if sample.window.Unit == "percent" {
		if ratio := *sample.window.Utilization; math.IsNaN(ratio) || ratio < 0 || ratio > 1 {
			return insufficient("invalid_utilization"), nil
		}
	}
	estimates := s.forkAccountCycleEstimatesWithLedger(ctx, *group, credential.ID, &sample.observation, nowMS, current.StartedAtMS, true)
	if len(estimates) != 1 {
		return insufficient("incomplete_estimate"), nil
	}
	estimate := estimates[0]
	current.Evidence = estimate.Evidence
	if estimate.blockedReason != "" {
		return insufficient(estimate.blockedReason), nil
	}
	if estimate.Unit != source.Unit {
		old.Status, old.Suspended = "incompatible_unit", true
		return old, nil
	}
	total, err := upstreamLedgerAmount(estimate)
	if err != nil {
		return insufficient("invalid_estimate"), nil
	}
	current.TotalNanoUSD, current.Estimated, current.Status = total, estimate.Estimated, "current"
	if estimate.Method == "observed_ratio" {
		current.ReferenceNanoUSD = total
		current.Status = "approximate"
	}
	return current, nil
}

// Only a mature, matched USD estimate supplies a legacy reference. A low
// utilization estimate from an older deployment must not become its own prior.
func trustedUpstreamCapacity(old accessquota.UpstreamBudget) int64 {
	if old.Suspended {
		return 0
	}
	if old.ReferenceNanoUSD > 0 {
		return old.ReferenceNanoUSD
	}
	ratio, err := strconv.ParseFloat(old.Evidence.UsedRatio, 64)
	if err == nil && ratio >= .10 && old.Evidence.Basis == upstreamQuotaObservedCostBasis && old.Evidence.PaidSamples >= upstreamQuotaMinPaidSamples {
		return old.TotalNanoUSD
	}
	return 0
}

func useUpstreamCapacityReference(budget accessquota.UpstreamBudget) accessquota.UpstreamBudget {
	budget.TotalNanoUSD = budget.ReferenceNanoUSD
	budget.Estimated = true
	budget.Status = "historical_reference"
	if budget.TotalNanoUSD <= 0 {
		budget.Status = "low_utilization"
	}
	return budget
}

func newUpstreamQuotaAnchor(sample upstreamQuotaSample, nowMS int64) accessquota.UpstreamBudget {
	return accessquota.UpstreamBudget{StartedAtMS: sample.startMS, EndsAtMS: sample.endMS,
		ObservedAtMS: sample.observedAtMS, ObservationVersion: sample.version, UpdatedAtMS: nowMS}
}

// An anchor that never granted capacity or recorded exhaustion must not pin
// later observations to an overlapping, obsolete window.
func upstreamQuotaCanReplaceUntrustedAnchor(old accessquota.UpstreamBudget, sample upstreamQuotaSample) bool {
	return old.TotalNanoUSD == 0 && !old.Exhausted && !old.Suspended &&
		sample.version > old.ObservationVersion && sample.observedAtMS > old.ObservedAtMS &&
		sample.startMS > old.StartedAtMS && sample.endMS > old.EndsAtMS
}

func upstreamQuotaSourceMatches(source accessquota.UpstreamSource, credential models.Credential, group models.Group) bool {
	return group.ID == source.GroupID && credential.GroupID == group.ID && credential.ID == source.CredentialID &&
		group.Enabled && credential.Status == models.CredentialStatusActive && source.Account == quotaResetIdentity(credential) &&
		stateloader.CredentialIdentityGeneration(credential.IdentityFingerprint, group.ChannelID, string(group.ConnectionType), json.RawMessage(group.Params)) == source.Identity
}

func upstreamQuotaExhausted(window ObservationQuotaWindow) bool {
	if window.State == "exhausted" || window.Utilization != nil && *window.Utilization == 1 {
		return true
	}
	_, _, remaining, valid := forkAccountProviderUSD(window)
	return window.Unit == "usd" && valid && remaining == "0"
}

func upstreamQuotaSameActiveAnchor(budget accessquota.UpstreamBudget, sample upstreamQuotaSample, nowMS int64) bool {
	return budget.StartedAtMS > 0 && budget.StartedAtMS <= sample.observedAtMS && sample.observedAtMS < budget.EndsAtMS && nowMS < budget.EndsAtMS &&
		quotaResetSameAnchor(budget.StartedAtMS, sample.startMS) && quotaResetSameAnchor(budget.EndsAtMS, sample.endMS)
}

func upstreamQuotaFallback(old accessquota.UpstreamBudget, nowMS int64, status string) accessquota.UpstreamBudget {
	if !old.Suspended && nowMS < old.EndsAtMS && old.TotalNanoUSD > 0 {
		if old.Status != "historical_reference" {
			old.Status = "last_trusted:" + status
		}
		return old
	}
	if old.EndsAtMS != 0 {
		old.Status = status
		return old
	}
	return accessquota.UpstreamBudget{Status: status}
}

func upstreamLedgerAmount(estimate ForkAccountCycleEstimate) (int64, error) {
	if estimate.Unit == "usd" {
		amount, err := pricing.ParseUSD(estimate.Total)
		if err == nil && amount > 0 {
			return int64(amount), nil
		}
	} else if estimate.Unit == "glm_coding_credits" && estimate.Method == "fixed_plan" {
		amount, err := pricing.ParseUSD(estimate.Total)
		if err == nil && amount > 0 {
			return int64(amount) / (1_000_000_000 / pricing.GLMCodingNanoUSDPerCredit), nil
		}
	}
	return 0, fmt.Errorf("invalid upstream total or unit")
}

// Set a previously verified capacity reference for one currently observed
// early-cycle USD pool. It does not change any key rule or usage checkpoint.
type upstreamCapacityReferenceRequest struct {
	GroupID             uint   `json:"group_id"`
	CredentialID        uint   `json:"credential_id"`
	SourceID            string `json:"source_id"`
	WindowID            string `json:"window_id"`
	PeriodSeconds       int64  `json:"period_seconds"`
	ExpectedWindowEndMS int64  `json:"expected_window_end_ms"`
	TotalUSD            string `json:"total_usd"`
}

func (s *Server) handleUpstreamCapacityReference(c *gin.Context) {
	var req upstreamCapacityReferenceRequest
	if err := bindStrictJSON(c, &req); err != nil {
		writeServiceError(c, "upstream_capacity_reference", app_errors.ErrValidation)
		return
	}
	result, err := s.service.setUpstreamCapacityReference(c.Request.Context(), req)
	if err != nil {
		writeServiceError(c, "upstream_capacity_reference", err)
		return
	}
	response.SuccessI18n(c, "common.success", result)
}

func (s *Service) setUpstreamCapacityReference(ctx context.Context, req upstreamCapacityReferenceRequest) (map[string]any, error) {
	amount, err := pricing.ParseUSD(req.TotalUSD)
	if err != nil || amount <= 0 || req.GroupID == 0 || req.CredentialID == 0 || req.WindowID == "" || req.ExpectedWindowEndMS <= 0 {
		return nil, app_errors.ErrValidation
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var source accessquota.UpstreamSource
	for candidate := range upstreamQuotaSources(s.manager.Current()) {
		if candidate.GroupID == req.GroupID && candidate.CredentialID == req.CredentialID && candidate.SourceID == req.SourceID && candidate.WindowID == req.WindowID && candidate.PeriodSeconds == req.PeriodSeconds && candidate.Unit == "usd" {
			if source.CredentialID != 0 {
				return nil, app_errors.ErrValidation
			}
			source = candidate
		}
	}
	if source.CredentialID == 0 {
		return nil, app_errors.ErrValidation
	}
	var credential models.Credential
	var observation models.CredentialObservation
	if err := s.db.WithContext(ctx).Preload("Group").Where("id = ? AND group_id = ?", source.CredentialID, source.GroupID).Take(&credential).Error; err != nil {
		return nil, err
	}
	if credential.Group == nil || !upstreamQuotaSourceMatches(source, credential, *credential.Group) {
		return nil, app_errors.ErrValidation
	}
	if err := s.db.WithContext(ctx).Where("credential_id = ?", source.CredentialID).Take(&observation).Error; err != nil {
		return nil, err
	}
	nowMS := s.now().UnixMilli()
	sample, status := upstreamQuotaWindow(observation, credential, source, nowMS)
	if status != "" || sample.window.Unit != "percent" || sample.window.Utilization == nil || *sample.window.Utilization < 0 || *sample.window.Utilization >= .10 || !quotaResetSameAnchor(sample.endMS, req.ExpectedWindowEndMS) {
		return nil, app_errors.ErrValidation
	}
	pending, err := upstreamBudgetResetPending(s.db.WithContext(ctx), source, sample.observedAtMS)
	if err != nil {
		return nil, err
	}
	if pending {
		return nil, app_errors.ErrValidation
	}
	budgets := s.accessQuota.UpstreamBudgets()
	old := budgets[source]
	if old.Suspended || old.Exhausted || !upstreamQuotaSameActiveAnchor(old, sample, nowMS) {
		return nil, app_errors.ErrValidation
	}
	current := newUpstreamQuotaAnchor(sample, nowMS)
	current.StartedAtMS, current.EndsAtMS = old.StartedAtMS, old.EndsAtMS
	current.ReferenceNanoUSD = int64(amount)
	current = useUpstreamCapacityReference(current)
	budgets[source] = current
	if err := saveUpstreamQuotaBudgets(s.db.WithContext(ctx), budgets); err != nil {
		return nil, err
	}
	s.accessQuota.PublishUpstreamBudgets(budgets)
	return map[string]any{"group_id": req.GroupID, "credential_id": req.CredentialID, "window_id": req.WindowID, "source_id": req.SourceID, "period_seconds": req.PeriodSeconds, "window_ends_at_ms": current.EndsAtMS, "total_usd": req.TotalUSD, "status": current.Status}, nil
}
