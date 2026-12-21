package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"gpt-load/internal/accessquota"
	"gpt-load/internal/requestlog"
	"gpt-load/internal/storage/models"
)

func TestUpstreamQuotaRefreshReplacesUntrustedOverlappingAnchor(t *testing.T) {
	fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
	now := time.Unix(1_800_000_000, 0)
	fixture.service.now = func() time.Time { return now }
	oldEnd := now.Add(2 * time.Hour)
	seedUpstreamQuotaObservation(t, fixture, credentialID, now, oldEnd, 0)
	created, err := fixture.service.CreateAccessKey(t.Context(), upstreamQuotaCreateRequest("dynamic", groupID, credentialID, 480_000))
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	quota := fixture.accessQuota
	ticket, decision := quota.Admit(created.ID, now)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	quota.Complete(ticket, 3_000_000_000)
	now = now.Add(time.Minute)
	newEnd := oldEnd.Add(time.Hour)
	seedNewUpstreamQuotaWindow(t, fixture, credentialID, now, newEnd, 2)
	if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	view := quota.Snapshot(created.ID, now).Rules[0]
	if view.WindowEndsAtMS == nil || *view.WindowEndsAtMS != newEnd.UnixMilli() || view.UsedNanoUSD != 3_000_000_000 || view.EffectiveLimitNanoUSD != 12_000_000_000 {
		t.Fatalf("overlapping fallback did not advance without clearing usage: %#v", view)
	}
}

func TestAccessKeyCostLimitResetUsesCurrentUpstreamWindow(t *testing.T) {
	key := newUpstreamBoundCostLimitKey(t)
	source := key.service.manager.Current().AccessKeysByID[key.id].CostLimitRules[0].Upstream.Source
	otherRequest := upstreamQuotaCreateRequest("same account", source.GroupID, source.CredentialID, 100_000)
	otherRequest.Key = "sk-test-other-upstream-window"
	other, err := key.service.CreateAccessKey(t.Context(), otherRequest)
	if err != nil {
		t.Fatal(err)
	}
	otherRule := key.service.manager.Current().AccessKeysByID[other.ID].CostLimitRules[0]
	ticket, decision := key.accessQuota.Admit(key.id, key.now)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	key.accessQuota.Complete(ticket, 15_000_000_000)
	otherTicket, decision := key.accessQuota.Admit(other.ID, key.now)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	key.accessQuota.Complete(otherTicket, 2_000_000_000)
	otherBefore, _ := key.accessQuota.Checkpoint(other.ID, otherRule.ID)
	persistAccessQuotaCheckpoints(t, key.serviceFixture)
	now := key.now.Add(2 * time.Minute)
	key.service.now = func() time.Time { return now }
	oldEnd := key.now.Add(5 * time.Hour)
	key.accessQuota.PublishUpstreamBudgets(map[accessquota.UpstreamSource]accessquota.UpstreamBudget{
		source: {StartedAtMS: key.now.UnixMilli(), EndsAtMS: oldEnd.UnixMilli(), ObservedAtMS: key.now.UnixMilli(), UpdatedAtMS: key.now.UnixMilli(), ObservationVersion: 1, Status: "overlapping_window"},
	})
	newEnd := now.Add(5 * time.Hour)
	seedNewUpstreamQuotaWindow(t, key.serviceFixture, source.CredentialID, now, newEnd, 2)
	if err := key.service.ResetAccessKeyCostLimitRules(t.Context(), key.id, []uint{key.rule.ID}); err != nil {
		t.Fatal(err)
	}
	var checkpoint models.AccessKeyCostLimitState
	if err := key.db.Where("rule_id = ?", key.rule.ID).Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.UsedNanoUSD != 0 || checkpoint.WindowEndsAtMS == nil || *checkpoint.WindowEndsAtMS != newEnd.UnixMilli() || checkpoint.WindowStartedAtMS == nil || *checkpoint.WindowStartedAtMS != now.UnixMilli() {
		t.Fatalf("manual reset saved wrong checkpoint: %#v", checkpoint)
	}
	otherAfter, _ := key.accessQuota.Checkpoint(other.ID, otherRule.ID)
	if !reflect.DeepEqual(otherBefore, otherAfter) {
		t.Fatalf("manual reset rewrote the other key's checkpoint: %#v", otherAfter)
	}
	otherTicket, decision = key.accessQuota.Admit(other.ID, now)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	key.accessQuota.Complete(otherTicket, 1_000_000_000)
	if got, _ := key.accessQuota.Checkpoint(other.ID, otherRule.ID); got.UsedNanoUSD != 3_000_000_000 || *got.WindowEndsAtMS != *otherBefore.WindowEndsAtMS {
		t.Fatalf("ordinary admission restamped or cleared an overlapping ledger: %#v", got)
	}
	restarted := restartAccessQuota(t, key.serviceFixture)
	restarted.PublishUpstreamBudgets(nil) // Prove the shared anchor comes from the database.
	key.service.accessQuota = restarted
	if err := key.service.restoreUpstreamQuotas(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := restarted.UpstreamBudgets()[source]; got.EndsAtMS != newEnd.UnixMilli() || got.TotalNanoUSD != 0 {
		t.Fatalf("restart restored wrong shared budget: %#v", got)
	}
}

func TestAccessKeyCostLimitResetRejectsStaleUpstreamWindow(t *testing.T) {
	key := newUpstreamBoundCostLimitKey(t)
	ticket, decision := key.accessQuota.Admit(key.id, key.now)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	key.accessQuota.Complete(ticket, 15)
	persistAccessQuotaCheckpoints(t, key.serviceFixture)
	key.service.now = func() time.Time { return key.now.Add(upstreamQuotaFreshness + time.Minute) }
	err := key.service.ResetAccessKeyCostLimitRules(t.Context(), key.id, []uint{key.rule.ID})
	if !errors.Is(err, errUpstreamQuotaResetWindow) {
		t.Fatalf("reset with stale observation = %v", err)
	}
	got, ok := key.accessQuota.Checkpoint(key.id, key.rule.ID)
	if !ok || got.RuleRevision != key.rule.RuleRevision || got.UsedNanoUSD != 15 {
		t.Fatalf("rejected reset changed checkpoint: %#v", got)
	}
}

func TestAccessKeyCostLimitResetDoesNotDropInFlightCharges(t *testing.T) {
	key := newUpstreamBoundCostLimitKey(t)
	concurrency := key.service.manager.Concurrency()
	release, ok := concurrency.TryAcquireRequest(key.id, 0, 0)
	if !ok {
		t.Fatal("could not admit a request")
	}
	defer release()
	ticket, decision := key.accessQuota.Admit(key.id, key.now)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := key.service.ResetAccessKeyCostLimitRules(ctx, key.id, []uint{key.rule.ID}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reset with a request still in flight = %v", err)
	}
	key.accessQuota.Complete(ticket, 22)
	if got, _ := key.accessQuota.Checkpoint(key.id, key.rule.ID); got.RuleRevision != key.rule.RuleRevision || got.UsedNanoUSD != 22 {
		t.Fatalf("busy reset changed ledger: %#v", got)
	}
}

func TestAccessKeyCostLimitResetDoesNotReplaceExhaustedOverlappingAnchor(t *testing.T) {
	key := newUpstreamBoundCostLimitKey(t)
	source := key.service.manager.Current().AccessKeysByID[key.id].CostLimitRules[0].Upstream.Source
	budgets := key.accessQuota.UpstreamBudgets()
	budget := budgets[source]
	budget.Exhausted = true
	budgets[source] = budget
	key.accessQuota.PublishUpstreamBudgets(budgets)
	now := key.now.Add(3 * time.Minute)
	key.service.now = func() time.Time { return now }
	seedNewUpstreamQuotaWindow(t, key.serviceFixture, source.CredentialID, now, key.now.Add(time.Hour+75*time.Second), 2)
	err := key.service.ResetAccessKeyCostLimitRules(t.Context(), key.id, []uint{key.rule.ID})
	if !errors.Is(err, errUpstreamQuotaResetWindow) || key.accessQuota.UpstreamBudgets()[source] != budget || key.accessQuota.Check(key.id, now).Allowed {
		t.Fatalf("manual reset bypassed exhausted anchor: %v", err)
	}
}

func TestQuotaResetSyncRebasesUpstreamWindowAndKeepsNewCharges(t *testing.T) {
	for _, kind := range []string{"natural", "card", "already_aligned"} {
		t.Run(kind, func(t *testing.T) {
			fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
			now := time.Unix(1_800_000_000, 0)
			oldEnd := now.Add(2 * time.Hour)
			fixture.service.now = func() time.Time { return now }
			quotaResetTestEnable(t, fixture, groupID, true)
			seedUpstreamQuotaObservation(t, fixture, credentialID, now, oldEnd, 0)
			request := upstreamQuotaCreateRequest("linked", groupID, credentialID, 480_000)
			request.CostLimitRules.Values = append(request.CostLimitRules.Values, AccessKeyCostLimitRuleRequest{Kind: accessquota.KindTotal, LimitUSD: "100"})
			key, err := fixture.service.CreateAccessKey(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
				t.Fatal(err)
			}
			rules := fixture.service.manager.Current().AccessKeysByID[key.ID].CostLimitRules
			source := rules[1].Upstream.Source
			// A real reset must replace the old trusted amount, not carry it over.
			budgets := fixture.accessQuota.UpstreamBudgets()
			old := budgets[source]
			if kind != "card" {
				old.TotalNanoUSD, old.Status = 100_000_000_000, "approximate"
			}
			budgets[source] = old
			fixture.accessQuota.PublishUpstreamBudgets(budgets)
			charge := func(cost int64) {
				t.Helper()
				ticket, decision := fixture.accessQuota.Admit(key.ID, now)
				if !decision.Allowed {
					t.Fatal(decision)
				}
				fixture.accessQuota.Complete(ticket, cost)
				log := models.RequestLog{ID: fmt.Sprintf("upstream-reset-%d", cost), AccessKeyID: key.ID, CompletedAtMS: now.UnixMilli(), EstimatedCostNanoUSD: cost, Status: "success", UsageState: "complete", CostState: "priced", PricingCompleteness: "complete"}
				if err := fixture.db.Create(&log).Error; err != nil {
					t.Fatal(err)
				}
			}
			charge(100)
			var group models.Group
			var credential models.Credential
			if err := fixture.db.Take(&group, groupID).Error; err != nil {
				t.Fatal(err)
			}
			if err := fixture.db.Take(&credential, credentialID).Error; err != nil {
				t.Fatal(err)
			}
			oldObservedAt := now
			fixture.service.requestLogs = upstreamResetSettledLogs{}
			newStart := oldEnd
			var event quotaResetEvent
			if kind == "card" {
				newStart = now.Add(time.Minute)
				dispatched, completed := now.UnixMilli(), newStart.UnixMilli()
				requestDigest := resetCreditRequestDigest(groupID, credentialID, credential.IdentityFingerprint, "")
				operation := models.CredentialResetOperation{IdempotencyKey: resetCreditTestKey, RedeemRequestID: resetCreditTestKey, RequestDigest: requestDigest[:], GroupID: groupID, CredentialID: credentialID, State: models.CredentialResetOperationPrepared, CreatedAtMS: dispatched, UpdatedAtMS: dispatched}
				if err := fixture.db.Create(&operation).Error; err != nil {
					t.Fatal(err)
				}
				if err := fixture.service.persistResetCreditSyncIntent(t.Context(), &operation, group, credential, ""); err != nil {
					t.Fatal(err)
				}
				var prepared storedResetCreditRequest
				if err := json.Unmarshal(operation.ResultJSON, &prepared); err != nil {
					t.Fatal(err)
				}
				intent := prepared.SyncIntent
				if intent == nil || len(intent.BeforeWindows) != 1 || len(intent.TotalBaselines) != 1 || intent.TotalBaselines[key.ID] != 0 {
					t.Fatalf("missing dynamically bound key proof: %#v", intent)
				}
				raw, err := json.Marshal(storedResetCreditResult{Status: "succeeded", WindowsReset: 1, RedeemedAtMS: &completed, SyncIntent: intent})
				if err != nil {
					t.Fatal(err)
				}
				operation.State, operation.UpdatedAtMS, operation.CompletedAtMS, operation.ResultJSON = models.CredentialResetOperationSucceeded, completed, &completed, raw
				if err := fixture.db.Save(&operation).Error; err != nil {
					t.Fatal(err)
				}
				event = resetCreditEvent(operation, intent, intent.BeforeWindows[0])
			}
			newEnd := newStart.Add(5 * time.Hour)
			now = newStart.Add(2 * time.Minute)
			seedNewUpstreamQuotaWindow(t, fixture, credentialID, now, newEnd, 3)
			if kind != "card" {
				observed := func(at time.Time, version uint64, used float64, end time.Time) CredentialObservationResponse {
					result := quotaResetTestObservation(at, version, used, end.UnixMilli())
					result.Snapshot.QuotaWindows[0].ID = source.WindowID
					result.Snapshot.QuotaWindows[0].SourceID = source.SourceID
					return result
				}
				cursor := &quotaResetCursor{}
				cursor.observe(credential, group, observed(oldObservedAt, 1, 80, oldEnd), true)
				cursor.observe(credential, group, observed(newStart, 2, 0, newEnd), true)
				events := cursor.observe(credential, group, observed(now, 3, 0, newEnd), true)
				if len(events) != 1 || events[0].Kind != "natural" {
					t.Fatalf("natural reset was not confirmed: %#v", events)
				}
				event = events[0]
			}
			if kind != "natural" {
				// Exercise real admissions after a refresh but before reset sync.
				if err := fixture.service.refreshUpstreamQuotas(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			charge(123)
			if kind == "already_aligned" {
				fixture.accessQuota.PublishUpstreamBudgets(budgets)
			}
			result, err := fixture.service.syncQuotaReset(t.Context(), event)
			wantKeys, wantReason := 1, "synced"
			if kind == "already_aligned" {
				wantKeys, wantReason = 0, "already_aligned"
			}
			if err != nil || result.Keys != wantKeys || result.Reason != wantReason {
				t.Fatalf("sync = %#v, %v", result, err)
			}
			view := fixture.accessQuota.Snapshot(key.ID, now)
			if view.Rules[0].UsedNanoUSD != 223 || view.Rules[1].UsedNanoUSD != 123 || view.Rules[1].WindowEndsAtMS == nil || *view.Rules[1].WindowEndsAtMS != newEnd.UnixMilli() ||
				view.Rules[1].EffectiveLimitNanoUSD != 12_000_000_000 {
				t.Fatalf("reset rolled the wrong amount or window: %#v", view.Rules)
			}
			fixture.accessQuota.PublishUpstreamBudgets(nil)
			if err := fixture.service.restoreUpstreamQuotas(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := fixture.accessQuota.UpstreamBudgets()[source]; got.EndsAtMS != newEnd.UnixMilli() || got.TotalNanoUSD != 0 {
				t.Fatalf("restored budget = %#v", got)
			}
			charge(7)
			if _, err := fixture.service.syncQuotaReset(t.Context(), event); err != nil {
				t.Fatal(err)
			}
			if got := fixture.accessQuota.Snapshot(key.ID, now).Rules[1].UsedNanoUSD; got != 130 {
				t.Fatalf("replayed reset changed new fees: %d", got)
			}
		})
	}
}

type upstreamResetSettledLogs struct{ RequestLogReader }

func (upstreamResetSettledLogs) AwaitSettled(context.Context, int64) error { return nil }

type upstreamResetBlockingUsage struct {
	started, resume chan struct{}
}

func (r upstreamResetBlockingUsage) QueryCredentialWindowUsage(ctx context.Context, _ requestlog.CredentialWindowUsageQuery) (requestlog.CredentialWindowUsage, error) {
	close(r.started)
	select {
	case <-ctx.Done():
		return requestlog.CredentialWindowUsage{}, ctx.Err()
	case <-r.resume:
		return forkCycleUsage(50_000_000_000), nil
	}
}

func TestUpstreamQuotaRefreshRejectsConcurrentAnchorChange(t *testing.T) {
	fixture, groupID, credentialID := newSubscriptionCredentialFixture(t)
	now := time.Unix(1_800_000_000, 0)
	fixture.service.now = func() time.Time { return now }
	seedUpstreamQuotaObservation(t, fixture, credentialID, now, now.Add(time.Hour), .50)
	key, err := fixture.service.CreateAccessKey(t.Context(), upstreamQuotaCreateRequest("concurrent reset", groupID, credentialID, 480_000))
	if err != nil {
		t.Fatal(err)
	}
	source := fixture.service.manager.Current().AccessKeysByID[key.ID].CostLimitRules[0].Upstream.Source
	reader := upstreamResetBlockingUsage{started: make(chan struct{}), resume: make(chan struct{})}
	fixture.service.credentialWindowUsage = reader
	type outcome struct {
		retry bool
		err   error
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan outcome, 1)
	go func() {
		_, retry, err := fixture.service.recalculateUpstreamQuotas(ctx, observationFlightKey{})
		done <- outcome{retry, err}
	}()
	select {
	case <-reader.started:
	case <-ctx.Done():
		t.Fatal("refresh did not reach candidate evaluation")
	}
	// The old candidate must be discarded even without a config revision bump.
	fixture.service.writeMu.Lock()
	newEnd := now.Add(3 * time.Hour).UnixMilli()
	budget := accessquota.UpstreamBudget{StartedAtMS: newEnd - source.PeriodSeconds*1000, EndsAtMS: newEnd, Status: "awaiting_estimate"}
	fixture.accessQuota.PublishUpstreamBudgets(map[accessquota.UpstreamSource]accessquota.UpstreamBudget{source: budget})
	fixture.service.writeMu.Unlock()
	close(reader.resume)
	select {
	case got := <-done:
		if got.err != nil || !got.retry || fixture.accessQuota.UpstreamBudgets()[source] != budget {
			t.Fatalf("stale refresh was not discarded: %#v", got)
		}
	case <-ctx.Done():
		t.Fatal("refresh did not complete")
	}
}

func seedNewUpstreamQuotaWindow(t *testing.T, fixture serviceFixture, credentialID uint, at, end time.Time, version uint64) {
	t.Helper()
	seedUpstreamQuotaObservation(t, fixture, credentialID, at, end, 0)
	if err := fixture.db.Model(&models.CredentialObservation{}).Where("credential_id = ?", credentialID).Update("observation_version", version).Error; err != nil {
		t.Fatal(err)
	}
}
