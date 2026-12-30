package accessquota

import (
	"errors"
	"fmt"
	"time"
)

const FullSharePPM int64 = 1_000_000

var ErrUpstreamShare = errors.New("upstream budget allocation must use one window per account and period and not exceed 100%")

type UpstreamSource struct {
	GroupID       uint   `json:"group_id"`
	CredentialID  uint   `json:"credential_id"`
	Identity      uint64 `json:"identity"`
	Account       string `json:"account"`
	WindowID      string `json:"window_id"`
	SourceID      string `json:"source_id,omitempty"`
	Unit          string `json:"unit"`
	PeriodSeconds int64  `json:"period_seconds"`
}

type UpstreamAllocation struct {
	Source       UpstreamSource `json:"source"`
	SharePPM     int64          `json:"share_ppm"`
	StartAfterMS int64          `json:"start_after_ms,omitempty"`
}

func (allocation UpstreamAllocation) Enabled() bool { return allocation.Source.CredentialID != 0 }

func (source UpstreamSource) Allows(groupID, credentialID uint, identity uint64) bool {
	return source.CredentialID == 0 || (source.GroupID == groupID && source.CredentialID == credentialID && source.Identity == identity)
}

type UpstreamBudget struct {
	ObservationVersion uint64
	Suspended          bool
	Exhausted          bool
	StartedAtMS        int64
	EndsAtMS           int64
	ObservedAtMS       int64
	UpdatedAtMS        int64
	TotalNanoUSD       int64
	ReferenceNanoUSD   int64
	Estimated          bool
	Status             string
	Evidence           UpstreamBudgetEvidence `json:",omitempty,omitzero"`
}

type UpstreamBudgetEvidence struct {
	Basis        string `json:"basis"`
	WindowFromMS int64  `json:"window_from_ms"`
	WindowToMS   int64  `json:"window_to_ms"`
	UsedRatio    string `json:"used_ratio"`
	PricedUSD    string `json:"priced_usd"`
	PaidSamples  int64  `json:"paid_samples"`
	NoCharge     int64  `json:"no_charge"`
	Uncertain    int64  `json:"uncertain"`
	Incompatible int64  `json:"incompatible"`
	Auxiliary    bool   `json:"auxiliary_usage"`
}

type UpstreamView struct {
	Status       string
	ObservedAtMS int64
	UpdatedAtMS  int64
	Estimated    bool
	Evidence     UpstreamBudgetEvidence
}

func (runtime *Runtime) PublishUpstreamBudgets(budgets map[UpstreamSource]UpstreamBudget) {
	runtime.upstreamBudgets.Store(&budgets)
}

func (runtime *Runtime) upstreamSnapshot() map[UpstreamSource]UpstreamBudget {
	if budgets := runtime.upstreamBudgets.Load(); budgets != nil {
		return *budgets
	}
	return nil
}

func (runtime *Runtime) UpstreamBudgets() map[UpstreamSource]UpstreamBudget {
	budgets := make(map[UpstreamSource]UpstreamBudget)
	for source, budget := range runtime.upstreamSnapshot() {
		budgets[source] = budget
	}
	return budgets
}

func validUpstreamAllocation(rule Rule) bool {
	allocation := rule.Upstream
	source := allocation.Source
	return rule.Kind == KindPeriodic && source.GroupID != 0 && source.CredentialID != 0 &&
		source.Identity != 0 && source.Account != "" && source.WindowID != "" && source.Unit != "" &&
		source.PeriodSeconds == rule.PeriodSeconds && allocation.SharePPM >= 0 && allocation.SharePPM <= FullSharePPM
}

func ValidateUpstreamShares(definitions map[uint][]Rule) error {
	type poolKey struct {
		account string
		period  int64
	}
	shares := make(map[poolKey]UpstreamAllocation)
	for _, rules := range definitions {
		for _, rule := range rules {
			allocation := rule.Upstream
			if !allocation.Enabled() {
				continue
			}
			id := poolKey{allocation.Source.Account, allocation.Source.PeriodSeconds}
			if existing, exists := shares[id]; exists {
				if existing.Source != allocation.Source {
					return fmt.Errorf("%w: conflicting source", ErrUpstreamShare)
				}
				allocation.SharePPM += existing.SharePPM
			}
			if allocation.SharePPM > FullSharePPM {
				return ErrUpstreamShare
			}
			shares[id] = allocation
		}
	}
	return nil
}

func shareAmount(total, share int64) int64 {
	return total/FullSharePPM*share + total%FullSharePPM*share/FullSharePPM
}

func upstreamRuleView(rule *runtimeRule, nowMS int64, budgets map[UpstreamSource]UpstreamBudget) RuleView {
	allocation := rule.definition.Upstream
	budget := budgets[allocation.Source]
	info := &UpstreamView{Status: budget.Status, ObservedAtMS: budget.ObservedAtMS, UpdatedAtMS: budget.UpdatedAtMS, Estimated: budget.Estimated, Evidence: budget.Evidence}
	view := RuleView{Rule: rule.definition, Status: RuleStatusExhausted, UpstreamView: info, WindowGeneration: rule.windowGeneration}
	view.UsedNanoUSD = rule.usedNanoUSD
	if allocation.SharePPM == 0 {
		info.Status = "zero_share"
		return view
	}
	if budget.Suspended {
		return view
	}
	periodMS := allocation.Source.PeriodSeconds * time.Second.Milliseconds()
	aligned := budget.StartedAtMS > 0 && budget.EndsAtMS-budget.StartedAtMS == periodMS &&
		budget.StartedAtMS <= nowMS && nowMS < budget.EndsAtMS
	if aligned && budget.Exhausted {
		info.Status = "upstream_exhausted"
		view.WindowStartedAtMS, view.WindowEndsAtMS = &budget.StartedAtMS, &budget.EndsAtMS
		view.EffectiveLimitNanoUSD = shareAmount(budget.TotalNanoUSD, allocation.SharePPM)
		if rule.windowEndsAtMS != nil && *rule.windowEndsAtMS <= budget.StartedAtMS {
			view.UsedNanoUSD = 0
		}
		return view
	}
	start, end := budget.StartedAtMS, budget.EndsAtMS
	limit := shareAmount(budget.TotalNanoUSD, allocation.SharePPM)
	if aligned && budget.StartedAtMS < allocation.StartAfterMS && (rule.windowStartedAtMS == nil || *rule.windowEndsAtMS <= budget.StartedAtMS) {
		aligned = false
	}
	if !aligned || budget.TotalNanoUSD <= 0 {
		reason := info.Status
		if !aligned && budget.StartedAtMS <= nowMS && nowMS < budget.EndsAtMS {
			reason = "waiting_for_aligned_window"
		} else if reason == "" || reason == "current" || reason == "approximate" || reason == "upstream_exhausted" || reason == "last_trusted" {
			reason = "awaiting_window"
		}
		info.Status = "fallback:" + reason
		info.Estimated = true
		limit = rule.definition.LimitNanoUSD
		if !aligned {
			if periodicInactive(rule, nowMS) {
				if rule.inFlight != 0 {
					info.Status = "settling_previous_window"
					return view
				}
				view.Status, view.UsedNanoUSD = RuleStatusInactive, 0
				view.EffectiveLimitNanoUSD, view.RemainingNanoUSD = limit, limit
				return view
			}
			start, end = *rule.windowStartedAtMS, *rule.windowEndsAtMS
		}
	}
	if rule.windowStartedAtMS != nil {
		if *rule.windowEndsAtMS <= start {
			if rule.inFlight != 0 {
				info.Status = "settling_previous_window"
				return view
			}
			view.UsedNanoUSD = 0
		}
	}
	view.WindowStartedAtMS, view.WindowEndsAtMS = &start, &end
	view.EffectiveLimitNanoUSD = limit
	view.RemainingNanoUSD = remaining(view.EffectiveLimitNanoUSD, view.UsedNanoUSD)
	if view.RemainingNanoUSD > 0 {
		view.Status = RuleStatusAvailable
	}
	return view
}
