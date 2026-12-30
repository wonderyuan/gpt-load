package control

import (
	"errors"

	"gorm.io/gorm"

	"gpt-load/internal/accessquota"
	"gpt-load/internal/storage/models"
)

func (s *Service) loadManualUpstreamResetWindow(tx *gorm.DB, source accessquota.UpstreamSource, nowMS int64) (upstreamQuotaSample, error) {
	var credential models.Credential
	err := tx.Preload("Group").Where("id = ? AND group_id = ?", source.CredentialID, source.GroupID).Take(&credential).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return upstreamQuotaSample{}, errUpstreamQuotaResetWindow
	}
	if err != nil {
		return upstreamQuotaSample{}, err
	}
	if credential.Group == nil || !upstreamQuotaSourceMatches(source, credential, *credential.Group) || !s.supportsCredentialObservation(*credential.Group) {
		return upstreamQuotaSample{}, errUpstreamQuotaResetWindow
	}
	var observation models.CredentialObservation
	if err := tx.Where("credential_id = ?", credential.ID).Take(&observation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return upstreamQuotaSample{}, errUpstreamQuotaResetWindow
		}
		return upstreamQuotaSample{}, err
	}
	sample, status := upstreamQuotaWindow(observation, credential, source, nowMS)
	if status != "" {
		return upstreamQuotaSample{}, errUpstreamQuotaResetWindow
	}
	pending, err := upstreamBudgetResetPending(tx, source, sample.observedAtMS)
	if err != nil {
		return upstreamQuotaSample{}, err
	}
	if pending {
		return upstreamQuotaSample{}, errUpstreamQuotaResetWindow
	}
	return sample, nil
}

// A confirmed replacement inherits only its matched historical capacity. Keep a budget
// already based on the same anchor unless a newer reset invalidated it.
func resetUpstreamQuotaAnchor(old accessquota.UpstreamBudget, sample upstreamQuotaSample, nowMS, resetAtMS int64) (accessquota.UpstreamBudget, bool) {
	if sample.observedAtMS < old.ObservedAtMS || sample.version < old.ObservationVersion ||
		(sample.endMS < old.EndsAtMS && !upstreamQuotaSameActiveAnchor(old, sample, nowMS)) {
		return old, false
	}
	sameWindow := upstreamQuotaSameActiveAnchor(old, sample, nowMS)
	// A manual per-key reset is not proof that the whole account reset.
	if resetAtMS == 0 && !sameWindow && sample.startMS < old.EndsAtMS && !upstreamQuotaCanReplaceUntrustedAnchor(old, sample) {
		return old, false
	}
	exhausted := upstreamQuotaExhausted(sample.window)
	if sameWindow && !old.Suspended && old.ObservedAtMS >= resetAtMS && (!exhausted || old.Exhausted) {
		return old, true
	}
	budget := newUpstreamQuotaAnchor(sample, nowMS)
	budget.Status = "awaiting_estimate"
	if sample.window.Unit == "percent" && old.Estimated {
		budget.ReferenceNanoUSD = trustedUpstreamCapacity(old)
		if budget.ReferenceNanoUSD > 0 {
			budget = useUpstreamCapacityReference(budget)
		}
	}
	if exhausted {
		budget.Exhausted, budget.Status = true, "upstream_exhausted"
	}
	return budget, true
}
