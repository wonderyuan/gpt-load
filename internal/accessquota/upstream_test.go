package accessquota

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestUpstreamBudgetPreservesAdmissionsAcrossResizeAndCutover(t *testing.T) {
	source := UpstreamSource{GroupID: 1, CredentialID: 2, Identity: 3, Account: "test-account", WindowID: "week", Unit: "usd", PeriodSeconds: 600}
	rules := map[uint][]Rule{1: {{ID: 1, Revision: 1, Kind: KindPeriodic, LimitNanoUSD: 100, PeriodSeconds: 600,
		Upstream: UpstreamAllocation{Source: source, SharePPM: 900_000}}}}
	runtime := NewRuntime()
	if err := runtime.Reconcile(rules); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(6_000, 0)
	end := start.Add(600 * time.Second)
	now := start.Add(time.Minute)
	if view := runtime.Snapshot(1, now); !view.Allowed || view.Rules[0].UpstreamView.Status != "fallback:awaiting_window" {
		t.Fatal("expected fixed fallback without a trusted window")
	}
	publish := func(first, last time.Time, total int64) {
		runtime.PublishUpstreamBudgets(map[UpstreamSource]UpstreamBudget{source: {StartedAtMS: first.UnixMilli(), EndsAtMS: last.UnixMilli(), TotalNanoUSD: total}})
	}
	publish(start, end, 100)
	ticket, decision := runtime.Admit(1, now)
	second, secondDecision := runtime.Admit(1, now)
	if !decision.Allowed || !secondDecision.Allowed || runtime.Snapshot(1, now).Rules[0].EffectiveLimitNanoUSD != 90 {
		t.Fatal("90% share not effective")
	}
	runtime.Complete(ticket, 50)
	publish(start, end, 50)
	if decision = runtime.Check(1, now); decision.Allowed || decision.BlockingRules[0].UsedNanoUSD != 50 {
		t.Fatalf("shrink: %#v", decision)
	}
	publish(start, end, 100)
	if !runtime.Check(1, now).Allowed {
		t.Fatal("increased budget did not recover")
	}
	publish(end, end.Add(600*time.Second), 100)
	if runtime.Check(1, end).Allowed {
		t.Fatal("new admissions started before an old in-flight request settled")
	}
	runtime.Complete(second, 20)
	states := runtime.DirtySnapshots(-1)
	if len(states) != 1 || states[0].UsedNanoUSD != 70 || states[0].RuleRevision != 1 {
		t.Fatalf("old window settlement: %#v", states)
	}
	restarted := NewRuntime()
	if err := restarted.Restore(states); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Reconcile(rules); err != nil {
		t.Fatal(err)
	}
	restarted.PublishUpstreamBudgets(runtime.UpstreamBudgets())
	if _, decision := restarted.Admit(1, end); !decision.Allowed || restarted.Snapshot(1, end).Rules[0].UsedNanoUSD != 0 {
		t.Fatalf("new official window did not start: %#v", decision)
	}
}

func TestUpstreamAllocationPreservesModeSwitchAndConcurrentSettlements(t *testing.T) {
	source := UpstreamSource{GroupID: 1, CredentialID: 2, Identity: 3, Account: "test-account", WindowID: "cycle", Unit: "usd", PeriodSeconds: 600}
	fixedRule := Rule{ID: 1, Revision: 1, Kind: KindPeriodic, LimitNanoUSD: 1000, PeriodSeconds: 600}
	runtime := NewRuntime()
	if err := runtime.Reconcile(map[uint][]Rule{1: {fixedRule}}); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(6_000, 0)
	now := start.Add(time.Minute)
	tickets := make([]Ticket, 12)
	for index := range tickets {
		tickets[index], _ = runtime.Admit(1, start)
	}
	dynamic := fixedRule
	dynamic.Upstream = UpstreamAllocation{Source: source, SharePPM: 900_000, StartAfterMS: now.UnixMilli()}
	runtime.PublishUpstreamBudgets(map[UpstreamSource]UpstreamBudget{source: {StartedAtMS: start.UnixMilli(), EndsAtMS: start.Add(600 * time.Second).UnixMilli(), TotalNanoUSD: 100}})
	if err := runtime.Reconcile(map[uint][]Rule{1: {dynamic}}); err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	for _, ticket := range tickets {
		wait.Go(func() { runtime.Complete(ticket, 3) })
	}
	wait.Go(func() {
		for range 50 {
			runtime.PublishUpstreamBudgets(runtime.UpstreamBudgets())
		}
	})
	wait.Wait()
	if got := runtime.Snapshot(1, now).Rules[0]; got.UsedNanoUSD != 36 || got.EffectiveLimitNanoUSD != 90 {
		t.Fatalf("mode switch units: %#v", got)
	}
	if err := runtime.Reconcile(map[uint][]Rule{1: {fixedRule}}); err != nil {
		t.Fatal(err)
	}
	if got := runtime.Snapshot(1, now).Rules[0]; got.UsedNanoUSD != 36 || got.EffectiveLimitNanoUSD != 1000 {
		t.Fatalf("fixed mode units: %#v", got)
	}
	dynamic.Upstream.SharePPM = 0
	if err := runtime.Reconcile(map[uint][]Rule{1: {dynamic}}); err != nil {
		t.Fatal(err)
	}
	if runtime.Check(1, now).Allowed || shareAmount(19, 90_001) != 1 {
		t.Fatal("zero share or floor rounding is incorrect")
	}
	dynamic.Upstream.SharePPM = 900_000
	other := dynamic
	other.ID = 2
	other.Upstream.SharePPM = 100_001
	if err := runtime.Reconcile(map[uint][]Rule{1: {dynamic}, 2: {other}}); !errors.Is(err, ErrUpstreamShare) {
		t.Fatalf("overallocated pool accepted: %v", err)
	}
}

func TestUpstreamAllocationSwitchBackWaitsForExpiredWindowSettlement(t *testing.T) {
	source := UpstreamSource{GroupID: 1, CredentialID: 2, Identity: 3, Account: "test-account", WindowID: "cycle", Unit: "usd", PeriodSeconds: 600}
	fixed := Rule{ID: 1, Revision: 1, Kind: KindPeriodic, LimitNanoUSD: 100, PeriodSeconds: 600}
	dynamic := fixed
	dynamic.Upstream = UpstreamAllocation{Source: source, SharePPM: FullSharePPM}
	runtime := NewRuntime()
	start := time.Unix(6_000, 0)
	end := start.Add(10 * time.Minute)
	runtime.PublishUpstreamBudgets(map[UpstreamSource]UpstreamBudget{source: {StartedAtMS: start.UnixMilli(), EndsAtMS: end.UnixMilli(), TotalNanoUSD: 100}})
	if err := runtime.Reconcile(map[uint][]Rule{1: {dynamic}}); err != nil {
		t.Fatal(err)
	}
	ticket, decision := runtime.Admit(1, start)
	if !decision.Allowed {
		t.Fatal(decision)
	}
	if err := runtime.Reconcile(map[uint][]Rule{1: {fixed}}); err != nil {
		t.Fatal(err)
	}
	if _, decision := runtime.Admit(1, end); decision.Allowed {
		t.Fatal("fixed window started before the previous dynamic request settled")
	}
	runtime.Complete(ticket, 30)
	if states := runtime.DirtySnapshots(-1); len(states) != 1 || states[0].UsedNanoUSD != 30 {
		t.Fatalf("settlement was lost: %#v", states)
	}
	if _, decision := runtime.Admit(1, end); !decision.Allowed {
		t.Fatal("fixed admission did not resume")
	}
}

func TestUpstreamFallbackUsesOneLedgerAndDoesNotBypassExhaustion(t *testing.T) {
	source := UpstreamSource{GroupID: 1, CredentialID: 2, Identity: 3, Account: "account", WindowID: "cycle", Unit: "usd", PeriodSeconds: 600}
	rule := Rule{ID: 1, Revision: 1, Kind: KindPeriodic, LimitNanoUSD: 350, PeriodSeconds: 600,
		Upstream: UpstreamAllocation{Source: source, SharePPM: 900_000}}
	runtime := NewRuntime()
	if err := runtime.Reconcile(map[uint][]Rule{1: {rule}}); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(6_000, 0)
	end := start.Add(10 * time.Minute)
	if got := runtime.Snapshot(1, start); !got.Allowed || got.Rules[0].EffectiveLimitNanoUSD != 350 || got.Rules[0].WindowStartedAtMS != nil {
		t.Fatalf("fallback incorrectly multiplies the configured fixed amount or starts on read: %#v", got)
	}
	first, firstDecision := runtime.Admit(1, start)
	open, openDecision := runtime.Admit(1, start.Add(time.Minute))
	if !firstDecision.Allowed || !openDecision.Allowed {
		t.Fatal("cold start must permit requests within the cap")
	}
	runtime.Complete(first, 350)
	if runtime.Check(1, start.Add(time.Minute)).Allowed || runtime.Check(1, end).Allowed {
		t.Fatal("limit exceeded or previous in-flight charge bypassed")
	}
	runtime.Complete(open, 10)
	if got := runtime.Snapshot(1, end); !got.Allowed || got.Rules[0].UsedNanoUSD != 0 || got.Rules[0].EffectiveLimitNanoUSD != 350 {
		t.Fatalf("expired expense leaked or new fallback did not reopen: %#v", got)
	}
	later, _ := runtime.Admit(1, end)
	runtime.Complete(later, 100)
	budget := UpstreamBudget{StartedAtMS: end.Add(time.Minute).UnixMilli(), EndsAtMS: end.Add(11 * time.Minute).UnixMilli(), TotalNanoUSD: 400, Status: "current"}
	runtime.PublishUpstreamBudgets(map[UpstreamSource]UpstreamBudget{source: budget})
	now := end.Add(2 * time.Minute)
	if got := runtime.Snapshot(1, now); !got.Allowed || got.Rules[0].UsedNanoUSD != 100 || got.Rules[0].EffectiveLimitNanoUSD != 360 {
		t.Fatalf("trusted estimate did not retain same-window charges: %#v", got)
	}
	booked, _ := runtime.Admit(1, now)
	budget.Exhausted = true
	runtime.PublishUpstreamBudgets(map[UpstreamSource]UpstreamBudget{source: budget})
	runtime.Complete(booked, 20)
	if got := runtime.Snapshot(1, now); got.Allowed || got.Rules[0].UsedNanoUSD != 120 || got.Rules[0].RemainingNanoUSD != 0 || got.Rules[0].UpstreamView.Status != "upstream_exhausted" {
		t.Fatalf("upstream exhaustion must block without losing in-flight accounting: %#v", got)
	}
}
