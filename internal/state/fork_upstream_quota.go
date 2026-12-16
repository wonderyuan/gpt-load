package state

import (
	"errors"
	"fmt"

	"gpt-load/internal/accessquota"
	"gpt-load/internal/pricing"
)

var ErrUpstreamQuotaConfig = errors.New("invalid upstream quota configuration")

func (key AccessKeyView) UpstreamQuotaSource() accessquota.UpstreamSource {
	for _, rule := range key.CostLimitRules {
		if rule.Upstream.Enabled() {
			return rule.Upstream.Source
		}
	}
	return accessquota.UpstreamSource{}
}

func (source GroupView) UpstreamQuotaUnit() string {
	if source.GLMCodingCreditEnabled && pricing.IsGLMCodingTarget(source.ResolvedTarget) {
		return "glm_coding_credits"
	}
	return "usd"
}

func validateUpstreamQuotaRoute(snapshot *ConfigSnapshot, key AccessKeyView) error {
	source := key.UpstreamQuotaSource()
	if source.CredentialID == 0 {
		return nil
	}
	_, scoped := key.Filters.Groups[source.GroupID]
	group, enabled := snapshot.Groups[source.GroupID]
	if !scoped || len(key.Filters.Groups) != 1 || !enabled || source.Unit != group.UpstreamQuotaUnit() ||
		key.PriceMultiplier != pricing.DefaultPriceMultiplier || group.PriceMultiplier != pricing.DefaultPriceMultiplier ||
		snapshot.RequestAudit.Applies(key.ID) {
		return fmt.Errorf("%w: use the bound group exclusively, compatible accounting, no price multipliers or request audit", ErrUpstreamQuotaConfig)
	}
	return nil
}
