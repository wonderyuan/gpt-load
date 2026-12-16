package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"gpt-load/internal/accessquota"
	"gpt-load/internal/state"
	"gpt-load/internal/storage/models"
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
	reader.result.RequestCount = 20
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
	reader.result.EstimatedCostNanoUSD = 60_000_000_000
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
	if restarted.Check(created.ID, end).Allowed {
		t.Fatal("expired data entered new window")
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
	if got := restarted.Snapshot(created.ID, now).Rules[0]; got.UpstreamView.Status != "overlapping_window" || got.Status != accessquota.RuleStatusExhausted {
		t.Fatalf("uncertain reset must not reopen the expired window: %#v", got)
	}
	seedUpstreamQuotaObservation(t, fixture, credentialID, now, end.Add(5*time.Hour), .20)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot(created.ID, now).Rules[0]; got.Status != accessquota.RuleStatusAvailable || got.UsedNanoUSD != 0 {
		t.Fatalf("trusted next official window: %#v", got)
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
