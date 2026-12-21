package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpt-load/internal/accessquota"
	app_errors "gpt-load/internal/platform/errors"
	"gpt-load/internal/state"
	stateloader "gpt-load/internal/state/loader"
	"gpt-load/internal/storage/models"
)

const upstreamQuotaConfigLockKey = models.InternalSystemSettingPrefix + "fork_upstream_quota_config_lock"

var errUpstreamQuotaBinding = &app_errors.APIError{HTTPStatus: http.StatusBadRequest, Code: "UPSTREAM_QUOTA_BINDING", Message: "Unsupported upstream quota binding or routing configuration"}
var errUpstreamQuotaShare = &app_errors.APIError{HTTPStatus: http.StatusBadRequest, Code: "UPSTREAM_QUOTA_SHARE", Message: "Use one source per account and period; allocation must not exceed 100%"}
var errUpstreamQuotaResetWindow = &app_errors.APIError{HTTPStatus: http.StatusConflict, Code: "UPSTREAM_QUOTA_RESET_WINDOW", Message: "The upstream quota window could not be confirmed; refresh the account quota and retry"}
var errAccessKeyCostLimitResetBusy = &app_errors.APIError{HTTPStatus: http.StatusConflict, Code: "ACCESS_KEY_COST_LIMIT_RESET_BUSY", Message: "The key has requests in progress; retry after they finish"}

type UpstreamQuotaAllocation struct {
	GroupID      uint   `json:"group_id"`
	CredentialID uint   `json:"credential_id"`
	WindowID     string `json:"window_id"`
	SourceID     string `json:"source_id,omitempty"`
	Unit         string `json:"unit"`
	SharePPM     int64  `json:"share_ppm"`
}

func (allocation UpstreamQuotaAllocation) validate() error {
	if allocation.GroupID == 0 || allocation.CredentialID == 0 || allocation.WindowID == "" ||
		len(allocation.WindowID) > 255 || len(allocation.SourceID) > 255 ||
		allocation.WindowID != strings.TrimSpace(allocation.WindowID) || allocation.SourceID != strings.TrimSpace(allocation.SourceID) ||
		allocation.Unit != "usd" && allocation.Unit != "glm_coding_credits" ||
		allocation.SharePPM < 0 || allocation.SharePPM > accessquota.FullSharePPM {
		return errUpstreamQuotaBinding
	}
	return nil
}

func upstreamAllocationWire(allocation accessquota.UpstreamAllocation) *UpstreamQuotaAllocation {
	if !allocation.Enabled() {
		return nil
	}
	source := allocation.Source
	return &UpstreamQuotaAllocation{GroupID: source.GroupID, CredentialID: source.CredentialID, WindowID: source.WindowID,
		SourceID: source.SourceID, Unit: source.Unit, SharePPM: allocation.SharePPM}
}

func lockUpstreamQuotaConfig(tx *gorm.DB, rules []normalizedAccessKeyCostLimitRule) error {
	if tx.Dialector.Name() == "sqlite" {
		return nil
	}
	bound := false
	for _, rule := range rules {
		bound = bound || rule.Upstream != nil
	}
	if !bound {
		return nil
	}
	lock := models.SystemSetting{Key: upstreamQuotaConfigLockKey, Value: "1"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&lock).Error; err != nil {
		return app_errors.ParseDBError(err)
	}
	var row models.SystemSetting
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where(&models.SystemSetting{Key: lock.Key}).Take(&row).Error; err != nil {
		return app_errors.ParseDBError(err)
	}
	return nil
}

func (s *Service) prepareUpstreamQuotaRules(tx *gorm.DB, keyID uint, rules []normalizedAccessKeyCostLimitRule) error {
	for index, rule := range rules {
		if rule.Upstream == nil {
			continue
		}
		binding := *rule.Upstream
		var credential models.Credential
		query := tx.Preload("Group").Where("id = ? AND group_id = ?", binding.CredentialID, binding.GroupID).Take(&credential)
		if errors.Is(query.Error, gorm.ErrRecordNotFound) || query.Error == nil && (credential.Group == nil || !credential.Group.Enabled ||
			credential.Status != models.CredentialStatusActive || !s.supportsCredentialObservation(*credential.Group)) {
			return errUpstreamQuotaBinding
		}
		if query.Error != nil {
			return app_errors.ParseDBError(query.Error)
		}
		group := *credential.Group
		source := accessquota.UpstreamSource{GroupID: binding.GroupID, CredentialID: binding.CredentialID,
			Identity: stateloader.CredentialIdentityGeneration(credential.IdentityFingerprint, group.ChannelID, string(group.ConnectionType), json.RawMessage(group.Params)),
			Account:  quotaResetIdentity(credential), WindowID: binding.WindowID, SourceID: binding.SourceID,
			Unit: binding.Unit, PeriodSeconds: rule.PeriodSeconds}
		allocation := accessquota.UpstreamAllocation{Source: source, SharePPM: binding.SharePPM}
		newBinding := true
		if rule.ID != 0 {
			var row models.AccessKeyCostLimitRule
			if err := tx.Where("id = ? AND access_key_id = ?", rule.ID, keyID).Take(&row).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errUpstreamQuotaBinding
				}
				return app_errors.ParseDBError(err)
			}
			previous, err := stateloader.AccessQuotaRule(row)
			if err != nil {
				return err
			}
			if previous.Upstream.Enabled() && previous.Upstream.Source != source || previous.PeriodSeconds != rule.PeriodSeconds {
				return errUpstreamQuotaBinding
			}
			allocation.StartAfterMS = previous.Upstream.StartAfterMS
			newBinding = !previous.Upstream.Enabled()
			if newBinding {
				allocation.StartAfterMS = s.now().UnixMilli()
			}
		}
		if newBinding {
			var stored models.CredentialObservation
			query := tx.Where("credential_id = ?", credential.ID).Take(&stored)
			if query.Error != nil && !errors.Is(query.Error, gorm.ErrRecordNotFound) {
				return app_errors.ParseDBError(query.Error)
			}
			sample, status := upstreamQuotaWindow(stored, credential, source, s.now().UnixMilli())
			if status != "" {
				return errUpstreamQuotaBinding
			}
			if binding.Unit == "glm_coding_credits" && !s.forkAccountGLMProCreditPlan(group, sample.observation.Snapshot.Plan.Name) ||
				sample.window.Unit == "percent" && source.Unit == "usd" && source.SourceID != "" && source.SourceID != group.ChannelID {
				return errUpstreamQuotaBinding
			}
		}
		encoded, err := json.Marshal(allocation)
		if err != nil {
			return fmt.Errorf("encode upstream quota: %w", err)
		}
		value := string(encoded)
		rules[index].StoredUpstream = &value
	}
	return nil
}

func mapUpstreamQuotaConfigError(err error) error {
	if errors.Is(err, accessquota.ErrUpstreamShare) {
		return errUpstreamQuotaShare
	}
	if errors.Is(err, state.ErrUpstreamQuotaConfig) {
		return errUpstreamQuotaBinding
	}
	return err
}
