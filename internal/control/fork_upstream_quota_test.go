package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"gpt-load/internal/accessquota"
	"gpt-load/internal/channel"
	"gpt-load/internal/platform/config"
	"gpt-load/internal/requestlog"
	"gpt-load/internal/state"
	"gpt-load/internal/storage/models"
	subscriptionruntime "gpt-load/internal/subscription/runtime"
)

func seedUpstreamQuotaObservation(t *testing.T, fixture serviceFixture, credentialID uint, at, end time.Time, ratio float64) {
	t.Helper()
	var credential models.Credential
	if err := fixture.db.Take(&credential, credentialID).Error; err != nil {
		t.Fatal(err)
	}
	window := forkCycleWindow("provider-window", 18000, end.UnixMilli(), ratio)
	observed := at.UnixMilli()
	encoded, err := json.Marshal(CredentialObservationSnapshot{QuotaWindows: []ObservationQuotaWindow{window}})
	if err != nil {
		t.Fatal(err)
	}
	row := models.CredentialObservation{CredentialID: credentialID, IdentityFingerprint: credential.IdentityFingerprint,
		State: models.CredentialObservationFresh, ObservedAtMS: &observed, LastAttemptAtMS: &observed,
		SchemaVersion: 1, ObservationVersion: 1, UpdatedAtMS: observed, SnapshotJSON: models.JSON(encoded)}
	if err := fixture.db.Save(&row).Error; err != nil {
		t.Fatal(err)
	}
}

func upstreamQuotaCreateRequest(name string, groupID, credentialID uint, share int64) AccessKeyCreateRequest {
	return AccessKeyCreateRequest{Name: name, Filters: &AccessKeyFilters{Groups: []uint{groupID}},
		CostLimitRules: OptionalAccessKeyCostLimitRules{Set: true, Values: []AccessKeyCostLimitRuleRequest{
			{Kind: accessquota.KindPeriodic, LimitUSD: "12", PeriodSeconds: 18000,
				Upstream: &UpstreamQuotaAllocation{GroupID: groupID, CredentialID: credentialID, WindowID: "provider-window", Unit: "usd", SharePPM: share}},
		}},
	}
}

func TestUpstreamQuotaApproximationRequiresUsableRatioAndPaidSamples(t *testing.T) {
	for _, test := range []struct {
		name, status string
		ratio        float64
		paid         int64
		want         int64
	}{
		{"early window without reference", "fallback:low_utilization", .03, 8183, 12_000_000_000},
		{"no utilization", "fallback:low_utilization", 0, 8183, 12_000_000_000},
		{"no paid samples", "fallback:small_sample", .50, 0, 12_000_000_000},
		{"invalid utilization", "fallback:invalid_utilization", 1.01, 8183, 12_000_000_000},
		{"enough partial evidence", "approximate", .50, 8183, 480_960_000_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
			now := time.Unix(1_800_000_000, 0)
			fixture.service.now = func() time.Time { return now }
			seedUpstreamQuotaObservation(t, fixture, credentialID, now, now.Add(time.Hour), test.ratio)
			created, err := fixture.service.CreateAccessKey(t.Context(), upstreamQuotaCreateRequest("dynamic", groupID, credentialID, 480_000))
			if err != nil {
				t.Fatal(err)
			}
			reader := &forkCycleUsageReader{result: forkCycleUsage(501_000_000_000)}
			reader.result.PartialCount = 22
			reader.result.PricingSample = requestlog.CredentialWindowPricingSample{NanoUSD: 501_000_000_000, PaidSamples: test.paid, NoCharge: 2110, Uncertain: 111}
			fixture.service.credentialWindowUsage = reader
			if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := test.want
			if got := fixture.service.accessQuota.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != test.status || got.EffectiveLimitNanoUSD != want {
				t.Fatalf("budget = %#v, status = %s; want %s / %d", got, got.UpstreamView.Status, test.status, want)
			}
			if test.ratio == .03 {
				before := fixture.accessQuota.Snapshot(created.ID, now).Rules[0]
				_, err := fixture.service.setUpstreamCapacityReference(t.Context(), upstreamCapacityReferenceRequest{GroupID: groupID, CredentialID: credentialID, WindowID: "provider-window", PeriodSeconds: 18000, ExpectedWindowEndMS: now.Add(time.Hour).UnixMilli(), TotalUSD: "100"})
				if err != nil {
					t.Fatal(err)
				}
				after := fixture.accessQuota.Snapshot(created.ID, now).Rules[0]
				if after.UsedNanoUSD != before.UsedNanoUSD || after.Revision != before.Revision || after.EffectiveLimitNanoUSD != 48_000_000_000 || after.UpstreamView.Status != "historical_reference" {
					t.Fatalf("capacity reference changed usage or was not applied: %#v", after)
				}
				fixture.accessQuota.PublishUpstreamBudgets(nil)
				if err := fixture.service.restoreUpstreamQuotas(t.Context()); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
				seedUpstreamQuotaObservation(t, fixture, credentialID, now, now.Add(59*time.Minute), .09)
				if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := fixture.accessQuota.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 48_000_000_000 || got.UpstreamView.Status != "historical_reference" {
					t.Fatalf("early estimate replaced persisted reference: %#v", got)
				}
				now = now.Add(time.Minute)
				seedUpstreamQuotaObservation(t, fixture, credentialID, now, now.Add(58*time.Minute), .10)
				if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := fixture.accessQuota.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != "approximate" || got.EffectiveLimitNanoUSD == 48_000_000_000 {
					t.Fatalf("mature ratio did not recalibrate: %#v", got)
				}

			}

		})
	}
}

func TestUpstreamQuotaRefreshChangesEstimatesWithoutChangingRuleAndRestoresBudget(t *testing.T) {
	fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
	now := time.Unix(1_800_000_000, 0)
	end := now.Add(time.Hour)
	fixture.service.now = func() time.Time { return now }
	seedUpstreamQuotaObservation(t, fixture, credentialID, now.Add(-time.Minute), end, .20)
	created, err := fixture.service.CreateAccessKey(t.Context(), upstreamQuotaCreateRequest("dynamic", groupID, credentialID, 900_000))
	if err != nil {
		t.Fatal(err)
	}
	reader := &forkCycleUsageReader{result: forkCycleUsage(20_000_000_000)}
	reader.result.PricingSample = requestlog.CredentialWindowPricingSample{NanoUSD: 20_000_000_000, PaidSamples: 8_183, NoCharge: 2_110, Uncertain: 111}
	fixture.service.credentialWindowUsage = reader
	quota := fixture.service.accessQuota
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := quota.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 90_000_000_000 || got.LimitNanoUSD != 12_000_000_000 {
		t.Fatalf("effective vs fixed: %#v", got)
	}
	ticket, decision := quota.Admit(created.ID, now)
	if !decision.Allowed {
		t.Fatalf("admission: %#v", decision)
	}
	quota.Complete(ticket, 50_000_000_000)
	now = now.Add(10 * time.Minute)
	seedUpstreamQuotaObservation(t, fixture, credentialID, now.Add(-time.Minute), end, .50)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := quota.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 36_000_000_000 || got.UsedNanoUSD != 50_000_000_000 || got.Status != accessquota.RuleStatusExhausted {
		t.Fatalf("contraction: %#v", got)
	}
	now = now.Add(10 * time.Minute)
	seedUpstreamQuotaObservation(t, fixture, credentialID, now.Add(-time.Minute), end, .60)
	reader.result.PricingSample.NanoUSD = 60_000_000_000
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !quota.Check(created.ID, now).Allowed {
		t.Fatal("new model mix did not recover quota")
	}
	reader.err = errors.New("temporary usage read failure")
	now = now.Add(10 * time.Minute)
	seedUpstreamQuotaObservation(t, fixture, credentialID, now.Add(-time.Minute), end, .80)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := quota.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 90_000_000_000 || got.UpstreamView.Status != "last_trusted:incomplete_estimate" || got.Revision != 1 {
		t.Fatalf("same-window fallback: %#v", got)
	}
	restarted := accessquota.NewRuntime()
	if err := restarted.Restore(quota.DirtySnapshots(-1)); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Reconcile(fixture.manager.Current().AccessQuotaDefinitions()); err != nil {
		t.Fatal(err)
	}
	fixture.service.accessQuota = restarted
	if err := fixture.service.restoreUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 90_000_000_000 || got.UsedNanoUSD != 50_000_000_000 || got.UpstreamView.Status != "last_trusted" {
		t.Fatalf("restart fallback: %#v", got)
	}
	if got := restarted.Snapshot(created.ID, end).Rules[0]; got.EffectiveLimitNanoUSD != 12_000_000_000 || got.UsedNanoUSD != 0 || got.Status != accessquota.RuleStatusInactive {
		t.Fatalf("expired trusted amount or usage entered fallback window: %#v", got)
	}
	now = end.Add(time.Minute)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	reader.err = nil
	seedUpstreamQuotaObservation(t, fixture, credentialID, now, end.Add(2*time.Hour), .20)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != "fallback:overlapping_window" || got.EffectiveLimitNanoUSD != 12_000_000_000 || got.UsedNanoUSD != 0 {
		t.Fatalf("uncertain reset must use a separate fixed fallback: %#v", got)
	}
	seedUpstreamQuotaObservation(t, fixture, credentialID, now, end.Add(5*time.Hour), .20)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot(created.ID, now).Rules[0]; got.Status != accessquota.RuleStatusAvailable || got.UsedNanoUSD != 0 {
		t.Fatalf("trusted next official window: %#v", got)
	}
}

func TestManualUpstreamQuotaRefreshPublishesBeforeAdminResponse(t *testing.T) {
	initControlI18n(t)
	fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
	now := time.Unix(1_800_000_000, 0)
	end := now.Add(time.Hour)
	fixture.service.now = func() time.Time { return now }
	seedUpstreamQuotaObservation(t, fixture, credentialID, now.Add(-time.Minute), end, .20)
	created, err := fixture.service.CreateAccessKey(t.Context(), upstreamQuotaCreateRequest("manual", groupID, credentialID, 900_000))
	if err != nil {
		t.Fatal(err)
	}
	otherGroup, otherCredential := createHomeSubscriptionCredential(t, fixture, "other-source", "other-source", "other@example.com")
	seedUpstreamQuotaObservation(t, fixture, otherCredential.ID, now.Add(-time.Minute), end, .20)
	if _, err := fixture.service.CreateAccessKey(t.Context(), upstreamQuotaCreateRequest("unrelated", otherGroup, otherCredential.ID, 900_000)); err != nil {
		t.Fatal(err)
	}
	runtime := fixture.service.accessQuota
	ticket, decision := runtime.Admit(created.ID, now)
	if !decision.Allowed {
		t.Fatal("missing estimates blocked a configured fallback")
	}
	runtime.Complete(ticket, 2_000_000_000)
	reader := &forkCycleUsageReader{result: forkCycleUsage(20_000_000_000)}
	reader.result.PricingSample = requestlog.CredentialWindowPricingSample{NanoUSD: 20_000_000_000, PaidSamples: 8_183, NoCharge: 2_110, Uncertain: 111}
	fixture.service.credentialWindowUsage = reader
	window := forkCycleWindow("provider-window", 18000, end.UnixMilli(), .20)
	fail, partial, quotaObserved := false, false, true
	fixture.service.observeSubscriptionAccount = func(context.Context, channel.ID, subscriptionruntime.Credential, subscriptionruntime.Target) (subscriptionruntime.Observation, error) {
		if fail {
			return subscriptionruntime.Observation{}, errors.New("provider error")
		}
		windows := []ObservationQuotaWindow{}
		if quotaObserved {
			windows = append(windows, window)
		}
		return subscriptionruntime.Observation{QuotaObserved: quotaObserved, QuotaObservedAt: now, Partial: partial,
			Payload: []byte(observationJSON(t, CredentialObservationSnapshot{QuotaWindows: windows}))}, nil
	}
	engine := gin.New()
	NewServer(&config.Config{AuthKey: authTestKey}, fixture.service).RegisterRoutes(engine)
	path := fmt.Sprintf("/api/groups/%d/credentials/%d/observation-refresh", groupID, credentialID)
	sync := func(code int, contains string) {
		t.Helper()
		result := performForkOverviewMutation(engine, http.MethodPost, path, authTestKey, `{}`)
		if result.Code != code || !strings.Contains(result.Body.String(), contains) {
			t.Fatalf("sync status = %d, body = %s", result.Code, result.Body)
		}
	}
	now = now.Add(time.Minute)
	sync(http.StatusOK, `"upstream_quota_refresh":"recalculated"`)
	if got := runtime.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != "approximate" || got.EffectiveLimitNanoUSD != 90_000_000_000 || got.UsedNanoUSD != 2_000_000_000 || got.UpstreamView.Evidence.PaidSamples != 8_183 {
		t.Fatalf("manual sync didn't immediately publish or carry forward usage: %#v", got)
	}
	if budgets := runtime.UpstreamBudgets(); len(budgets) != 1 {
		t.Fatalf("sync evaluated an unrelated binding: %d budgets", len(budgets))
	}
	if result := performHomeRequest(engine, "/api/fork/key-quotas", authTestKey); result.Code != http.StatusOK || !strings.Contains(result.Body.String(), `"limit_usd":"90"`) || !strings.Contains(result.Body.String(), `"no_charge":2110`) {
		t.Fatalf("Key quota overview not immediately updated: %d", result.Code)
	}
	window = forkCycleWindow("provider-window", 18000, end.Add(35*time.Second).UnixMilli(), .50)
	now = now.Add(time.Minute)
	sync(http.StatusOK, `"upstream_quota_refresh":"recalculated"`)
	if got := runtime.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != "approximate" || got.EffectiveLimitNanoUSD != 36_000_000_000 ||
		got.UsedNanoUSD != 2_000_000_000 || got.WindowEndsAtMS == nil || *got.WindowEndsAtMS != end.UnixMilli() || got.WindowGeneration != ticket.Rules[0].WindowGeneration {
		t.Fatalf("same-cycle reset jitter did not preserve the existing ledger anchor: %#v", got)
	}
	window = forkCycleWindow("provider-window", 18000, end.Add(75*time.Second).UnixMilli(), .75)
	now = now.Add(time.Minute)
	sync(http.StatusOK, `"upstream_quota_refresh":"recalculated"`)
	if got := runtime.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != "last_trusted:overlapping_window" || got.EffectiveLimitNanoUSD != 36_000_000_000 ||
		got.UsedNanoUSD != 2_000_000_000 || got.WindowEndsAtMS == nil || *got.WindowEndsAtMS != end.UnixMilli() {
		t.Fatalf("larger overlap was incorrectly accepted or accumulated across observations: %#v", got)
	}
	window = forkCycleWindow("provider-window", 18000, end.UnixMilli(), .50)
	partial, quotaObserved = true, false
	now = now.Add(time.Minute)
	sync(http.StatusOK, `"last_error_code":"observation_partial"`)
	if got := runtime.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 36_000_000_000 || got.UpstreamView.Status != "last_trusted:partial_observation" {
		t.Fatalf("incomplete sync changed usable trusted quota: %#v", got)
	}
	fail = true
	now = now.Add(time.Minute)
	sync(http.StatusBadGateway, `"code":"BAD_GATEWAY"`)
	if got := runtime.Snapshot(created.ID, now).Rules[0]; got.EffectiveLimitNanoUSD != 36_000_000_000 || got.UpstreamView.Status != "last_trusted:partial_observation" {
		t.Fatalf("failed sync overwrote the previous budget: %#v", got)
	}
	fail, partial, quotaObserved = false, false, true
	window.State = "exhausted"
	reader.err = errors.New("no reliable usage")
	now = now.Add(time.Minute)
	sync(http.StatusOK, `"upstream_quota_refresh":"recalculated"`)
	if got := runtime.Snapshot(created.ID, now); got.Allowed || got.Rules[0].UpstreamView.Status != "upstream_exhausted" {
		t.Fatalf("explicit upstream exhaustion must block even with no valid estimate: %#v", got)
	}
}

func TestUpstreamQuotaConcurrentConfigurationRejectsOverallocation(t *testing.T) {
	fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
	now := time.Unix(1_800_000_000, 0)
	fixture.service.now = func() time.Time { return now }
	seedUpstreamQuotaObservation(t, fixture, credentialID, now.Add(-time.Minute), now.Add(time.Hour), .20)
	var wait sync.WaitGroup
	outcomes := make(chan error, 2)
	for index := range 2 {
		wait.Go(func() {
			request := upstreamQuotaCreateRequest(fmt.Sprintf("allocation-%d", index), groupID, credentialID, 600_000)
			_, err := fixture.service.CreateAccessKey(t.Context(), request)
			outcomes <- err
		})
	}
	wait.Wait()
	close(outcomes)
	var accepted, rejected int
	for err := range outcomes {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, errUpstreamQuotaShare):
			rejected++
		default:
			t.Fatal(err)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("accepted %d, rejected %d", accepted, rejected)
	}
	request := upstreamQuotaCreateRequest("mixed", groupID, credentialID, 100_000)
	request.Filters = &AccessKeyFilters{}
	if _, err := fixture.service.CreateAccessKey(t.Context(), request); !errors.Is(err, errUpstreamQuotaBinding) {
		t.Fatalf("unscoped key accepted: %v", err)
	}
	for _, key := range fixture.manager.Current().AccessKeysByID {
		if key.UpstreamQuotaSource().CredentialID != 0 && key.Status != state.AccessKeyStatusActive {
			t.Fatal("accepted key not published")
		}
	}
}
