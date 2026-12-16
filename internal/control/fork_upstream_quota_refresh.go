package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpt-load/internal/accessquota"
	"gpt-load/internal/pricing"
	"gpt-load/internal/state"
	stateloader "gpt-load/internal/state/loader"
	"gpt-load/internal/storage/models"
)

const (
	upstreamQuotaRefreshInterval = 10 * time.Minute
	upstreamQuotaFreshness       = 20 * time.Minute
	upstreamQuotaCacheKey        = models.InternalSystemSettingPrefix + "fork_upstream_quota_budgets"
)

type UpstreamQuotaStatus struct {
	Status       string `json:"status"`
	ObservedAtMS int64  `json:"observed_at_ms,omitempty"`
	UpdatedAtMS  int64  `json:"updated_at_ms,omitempty"`
	Estimated    bool   `json:"estimated"`
}

func upstreamQuotaStatus(view *accessquota.UpstreamView) *UpstreamQuotaStatus {
	if view == nil {
		return nil
	}
	return &UpstreamQuotaStatus{Status: view.Status, ObservedAtMS: view.ObservedAtMS, UpdatedAtMS: view.UpdatedAtMS, Estimated: view.Estimated}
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
	if row.State != models.CredentialObservationFresh || row.LastErrorCode != "" {
		return upstreamQuotaSample{}, "stale_observation"
	}
	var stored credentialObservationSnapshotRecord
	if json.Unmarshal(row.SnapshotJSON, &stored) != nil {
		return upstreamQuotaSample{}, "missing_observation"
	}
	var sample upstreamQuotaSample
	for index, window := range stored.QuotaWindows {
		if window.ID != source.WindowID || window.SourceID != source.SourceID || window.WindowSeconds == nil || *window.WindowSeconds != source.PeriodSeconds {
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
			observation: CredentialObservationResponse{State: string(row.State), Snapshot: &storedCopy, ObservedAtMS: &observedMS}}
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
		if _, configured := sources[entry.Source]; configured && budget.TotalNanoUSD > 0 &&
			budget.StartedAtMS > 0 && budget.EndsAtMS-budget.StartedAtMS == entry.Source.PeriodSeconds*1000 &&
			budget.StartedAtMS <= budget.ObservedAtMS && budget.ObservedAtMS <= budget.UpdatedAtMS && budget.UpdatedAtMS <= nowMS {
			if !budget.Suspended {
				budget.Status = "last_trusted"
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
	if s.accessQuota == nil {
		return nil
	}
	snapshot := s.manager.Current()
	sources := upstreamQuotaSources(snapshot)
	if len(sources) == 0 {
		return nil
	}
	now := s.now()
	previous := s.accessQuota.UpstreamBudgets()
	budgets := make(map[accessquota.UpstreamSource]accessquota.UpstreamBudget, len(sources))
	for source := range sources {
		budget, err := s.evaluateUpstreamBudget(ctx, source, previous[source], now)
		if err != nil {
			return err
		}
		budgets[source] = budget
	}
	if maps.Equal(previous, budgets) {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.manager.Current() != snapshot {
		return nil
	}
	for source, budget := range budgets {
		if budget.Status != "current" || budget == previous[source] {
			continue
		}
		var observation models.CredentialObservation
		if err := s.db.WithContext(ctx).Where("credential_id = ?", source.CredentialID).Find(&observation).Error; err != nil {
			return err
		}
		var credential models.Credential
		if err := s.db.WithContext(ctx).Select("id", "identity_fingerprint").Where("id = ?", source.CredentialID).Find(&credential).Error; err != nil {
			return err
		}
		sample, status := upstreamQuotaWindow(observation, credential, source, s.now().UnixMilli())
		overlappingReset, err := upstreamBudgetResetPending(s.db.WithContext(ctx), source, budget.ObservedAtMS)
		if err != nil {
			return err
		}
		if status != "" || sample.version != budget.ObservationVersion || sample.observedAtMS != budget.ObservedAtMS || sample.endMS != budget.EndsAtMS || overlappingReset {
			budgets[source] = upstreamQuotaFallback(previous[source], s.now().UnixMilli(), "observation_changed")
		}
	}
	entries := make([]upstreamQuotaCacheEntry, 0, len(budgets))
	for source, budget := range budgets {
		if budget.TotalNanoUSD > 0 {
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
	if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at_ms"})}).
		Create(&models.SystemSetting{Key: upstreamQuotaCacheKey, Value: string(raw)}).Error; err != nil {
		return err
	}
	s.accessQuota.PublishUpstreamBudgets(budgets)
	return nil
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
	if group == nil || !group.Enabled || credential.Status != models.CredentialStatusActive ||
		stateloader.CredentialIdentityGeneration(credential.IdentityFingerprint, group.ChannelID, string(group.ConnectionType), json.RawMessage(group.Params)) != source.Identity ||
		!s.supportsCredentialObservation(*group) {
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
	if old.ObservedAtMS >= sample.observedAtMS {
		if nowMS < old.EndsAtMS {
			return old, nil
		}
		return fallback("no_new_observation"), nil
	}
	if old.EndsAtMS != 0 && sample.endMS != old.EndsAtMS && sample.startMS < old.EndsAtMS {
		return fallback("overlapping_window"), nil
	}
	estimates := s.forkAccountCycleEstimatesWithLedger(ctx, *group, credential.ID, &sample.observation, nowMS, true)
	if len(estimates) != 1 || !estimates[0].Complete {
		return fallback("incomplete_estimate"), nil
	}
	estimate := estimates[0]
	if estimate.Unit != source.Unit {
		old.Status, old.Suspended = "incompatible_unit", true
		return old, nil
	}
	if estimate.Method == "observed_ratio" && (estimate.sampleCount < 10 || sample.window.Utilization == nil || *sample.window.Utilization < .05) {
		return fallback("small_sample"), nil
	}
	total, err := upstreamLedgerAmount(estimate)
	if err != nil {
		return fallback("invalid_estimate"), nil
	}
	return accessquota.UpstreamBudget{StartedAtMS: sample.startMS, EndsAtMS: sample.endMS, ObservedAtMS: sample.observedAtMS,
		ObservationVersion: sample.version, UpdatedAtMS: nowMS, TotalNanoUSD: total, Estimated: estimate.Estimated, Status: "current"}, nil
}

func upstreamQuotaFallback(old accessquota.UpstreamBudget, nowMS int64, status string) accessquota.UpstreamBudget {
	if !old.Suspended && nowMS < old.EndsAtMS && old.TotalNanoUSD > 0 {
		old.Status = "last_trusted:" + status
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
