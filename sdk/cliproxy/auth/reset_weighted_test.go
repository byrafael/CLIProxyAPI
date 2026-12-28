package auth

import (
	"context"
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestResetWeightedSpreadsTraffic(t *testing.T) {
	for _, provider := range []string{"codex", "claude", "devin"} {
		for _, scheduled := range []bool{false, true} {
			t.Run(provider+"/scheduler="+strconv.FormatBool(scheduled), func(t *testing.T) {
				now := time.Now()
				early := resetTestAuth("early", provider, now, now.Add(24*time.Hour))
				late := resetTestAuth("late", provider, now, now.Add(6*24*time.Hour))
				unknown := &Auth{ID: "unknown", Provider: provider, Status: StatusActive}
				for _, a := range []*Auth{early, late} {
					reset := now.Add(6 * 24 * time.Hour)
					if a.ID == "early" {
						reset = now.Add(24 * time.Hour)
					}
					a.Quota.Signals["weekly_quota_reset_at"] = reset.Format(time.RFC3339)
				}
				registerSchedulerModels(t, provider, "weighted-reset-model", early.ID, late.ID, unknown.ID)
				selector := &WeightedRoundRobinSelector{ResetWeighted: true}
				scheduler := newSchedulerForTest(selector, early, late, unknown)
				auths := []*Auth{early, late, unknown}
				counts := map[string]int{}
				longestRun, run, previous := 0, 0, ""
				for i := 0; i < 1200; i++ {
					var got *Auth
					var err error
					if scheduled {
						// Lifecycle and request-result updates must keep the rotation.
						if i%10 == 0 {
							for _, candidate := range auths {
								scheduler.upsertAuth(candidate.Clone())
							}
						}
						got, err = scheduler.pickSingle(context.Background(), provider, "weighted-reset-model", cliproxyexecutor.Options{}, nil)
					} else {
						got, err = selector.Pick(context.Background(), provider, "weighted-reset-model", cliproxyexecutor.Options{}, auths)
					}
					if err != nil {
						t.Fatal(err)
					}
					counts[got.ID]++
					if scheduled {
						scheduler.upsertAuthResult(got.Clone(), []string{"weighted-reset-model"}, false)
					}
					if got.ID == previous {
						run++
					} else {
						previous, run = got.ID, 1
					}
					if run > longestRun {
						longestRun = run
					}
				}
				// Burn rates: a full week left over 1 day (7x baseline), over 6 days
				// (7/6x) and unknown (1x). Traffic follows those shares, and no
				// account is starved.
				want := map[string]float64{early.ID: 700, late.ID: 116, unknown.ID: 100}
				for id, weight := range want {
					share := float64(counts[id]) / 1200
					if expected := weight / 916; share < expected-0.02 || share > expected+0.02 || counts[id] == 0 {
						t.Fatalf("%s share %.3f, want %.3f: %v", id, share, expected, counts)
					}
				}
				t.Logf("1200 selections: %v; longest consecutive run %d", counts, longestRun)
			})
		}
	}
}

func TestResetWeightedFallbackAndEligibility(t *testing.T) {
	for _, scheduled := range []bool{false, true} {
		for _, data := range []string{"equal", "missing", "stale", "expired"} {
			t.Run(data+"/scheduler="+strconv.FormatBool(scheduled), func(t *testing.T) {
				now := time.Now()
				a := resetTestAuth("a", "codex", now, now.Add(time.Hour))
				b := resetTestAuth("b", "codex", now, now.Add(time.Hour))
				switch data {
				case "missing":
					a.Quota = QuotaState{}
					b.Quota = QuotaState{}
				case "stale":
					a.Quota.ObservedAt = now.Add(-25 * time.Hour)
					b.Quota.ObservedAt = a.Quota.ObservedAt
				case "expired":
					a = resetTestAuth("a", "codex", now, now.Add(-time.Hour))
					b = resetTestAuth("b", "codex", now, now.Add(-time.Hour))
				}
				zero := resetTestAuth("zero", "codex", now, now.Add(time.Minute))
				zero.Attributes = map[string]string{AttributeWeight: "0", "priority": "100"}
				cooled := resetTestAuth("cooled", "codex", now, now.Add(time.Minute))
				cooled.Unavailable = true
				cooled.Quota.Exceeded = true
				cooled.Quota.Reason = "credential_quota"
				cooled.Quota.NextRecoverAt = now.Add(time.Hour)
				registerSchedulerModels(t, "codex", "fallback-weighted-model", a.ID, b.ID, zero.ID, cooled.ID)
				selector := &WeightedRoundRobinSelector{ResetWeighted: true}
				scheduler := newSchedulerForTest(selector, a, b, zero, cooled)
				counts := map[string]int{}
				for i := 0; i < 100; i++ {
					var got *Auth
					var err error
					if scheduled {
						got, err = scheduler.pickSingle(context.Background(), "codex", "fallback-weighted-model", cliproxyexecutor.Options{}, nil)
					} else {
						got, err = selector.Pick(context.Background(), "codex", "fallback-weighted-model", cliproxyexecutor.Options{}, []*Auth{a, b, zero, cooled})
					}
					if err != nil {
						t.Fatal(err)
					}
					counts[got.ID]++
				}
				if counts["a"] != 50 || counts["b"] != 50 {
					t.Fatalf("baseline/eligibility: %v", counts)
				}
				if scheduled {
					got, err := scheduler.pickSingle(context.Background(), "codex", "fallback-weighted-model", cliproxyexecutor.Options{}, map[string]struct{}{"a": {}})
					if err != nil || got.ID != "b" {
						t.Fatalf("retry exclusion: %v, %v", got, err)
					}
				}
			})
		}
	}
}

func TestResetWeightedRenewalAndPriority(t *testing.T) {
	now := time.Now()
	a := resetTestAuth("a", "codex", now, now.Add(time.Hour))
	b := resetTestAuth("b", "codex", now, now.Add(6*24*time.Hour))
	registerSchedulerModels(t, "codex", "renewal-weighted-model", a.ID, b.ID)
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{ResetWeighted: true}, a, b)
	count := func() map[string]int {
		counts := map[string]int{}
		for i := 0; i < 500; i++ {
			got, err := scheduler.pickSingle(context.Background(), "codex", "renewal-weighted-model", cliproxyexecutor.Options{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			counts[got.ID]++
		}
		return counts
	}
	before := count()
	if before["a"] <= before["b"] || before["b"] == 0 {
		t.Fatalf("initial bias: %v", before)
	}
	a = resetTestAuth("a", "codex", now, now.Add(7*24*time.Hour))
	b = resetTestAuth("b", "codex", now, now.Add(time.Hour))
	scheduler.rebuild([]*Auth{a, b})
	after := count()
	if after["b"] <= after["a"] || after["a"] == 0 {
		t.Fatalf("renewal bias: %v", after)
	}
	a.Attributes = map[string]string{"priority": "10"}
	scheduler.rebuild([]*Auth{a, b})
	if counts := count(); counts["a"] != 500 {
		t.Fatalf("explicit priority lost: %v", counts)
	}
}

func TestResetWeightedMixedProviders(t *testing.T) {
	now := time.Now()
	a := resetTestAuth("mixed-a", "codex", now, now.Add(24*time.Hour))
	b := resetTestAuth("mixed-b", "claude", now, now.Add(6*24*time.Hour))
	registerSchedulerModels(t, "codex", "mixed-weighted-model", a.ID)
	registerSchedulerModels(t, "claude", "mixed-weighted-model", b.ID)
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{ResetWeighted: true}, a, b)
	counts := map[string]int{}
	for i := 0; i < 1000; i++ {
		got, provider, err := scheduler.pickMixed(context.Background(), []string{"codex", "claude"}, "mixed-weighted-model", cliproxyexecutor.Options{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if provider != got.Provider {
			t.Fatalf("provider=%s, picked=%s", provider, got.Provider)
		}
		counts[got.ID]++
	}
	// Codex renews in 1 day (700), Claude in 6 days (116).
	if counts[a.ID] < 830 || counts[a.ID] > 885 || counts[b.ID] < 100 {
		t.Fatalf("mixed traffic: %v", counts)
	}
}

func TestResetWeightedKeepsSessionBindings(t *testing.T) {
	now := time.Now()
	a := resetTestAuth("sticky-a", "codex", now, now.Add(time.Hour))
	b := resetTestAuth("sticky-b", "codex", now, now.Add(6*24*time.Hour))
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &WeightedRoundRobinSelector{ResetWeighted: true}, TTL: time.Hour})
	defer selector.Stop()
	opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "existing-session"}}
	first, err := selector.Pick(context.Background(), "codex", "sticky-model", opts, []*Auth{a, b})
	if err != nil {
		t.Fatal(err)
	}
	a = resetTestAuth("sticky-a", "codex", now, now.Add(7*24*time.Hour))
	b = resetTestAuth("sticky-b", "codex", now, now.Add(24*time.Hour))
	for i := 0; i < 10; i++ {
		got, err := selector.Pick(context.Background(), "codex", "sticky-model", opts, []*Auth{a, b})
		if err != nil || got.ID != first.ID {
			t.Fatalf("session moved: %v, %v", got, err)
		}
	}
	counts := map[string]int{}
	for i := 0; i < 500; i++ {
		fresh := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "new-" + strconv.Itoa(i)}}
		got, err := selector.Pick(context.Background(), "codex", "sticky-model", fresh, []*Auth{a, b})
		if err != nil {
			t.Fatal(err)
		}
		counts[got.ID]++
	}
	if counts[b.ID] <= counts[a.ID] || counts[a.ID] == 0 {
		t.Fatalf("new sessions did not balance: %v", counts)
	}
}

func TestResetWeightedHonorsCapacityWeights(t *testing.T) {
	for _, scheduled := range []bool{false, true} {
		t.Run(strconv.FormatBool(scheduled), func(t *testing.T) {
			now := time.Now()
			a := resetTestAuth("capacity-a", "codex", now, now.Add(24*time.Hour))
			b := resetTestAuth("capacity-b", "codex", now, now.Add(24*time.Hour))
			a.Attributes = map[string]string{AttributeWeight: "2"}
			registerSchedulerModels(t, "codex", "capacity-model", a.ID, b.ID)
			selector := &WeightedRoundRobinSelector{ResetWeighted: true}
			scheduler := newSchedulerForTest(selector, a, b)
			counts := map[string]int{}
			for i := 0; i < 300; i++ {
				var got *Auth
				var err error
				if scheduled {
					got, err = scheduler.pickSingle(context.Background(), "codex", "capacity-model", cliproxyexecutor.Options{}, nil)
				} else {
					got, err = selector.Pick(context.Background(), "codex", "capacity-model", cliproxyexecutor.Options{}, []*Auth{a, b})
				}
				if err != nil {
					t.Fatal(err)
				}
				counts[got.ID]++
			}
			if counts[a.ID] != 200 || counts[b.ID] != 100 {
				t.Fatalf("capacity weighting lost: %v", counts)
			}
		})
	}
}

// Pins and sticky sessions must charge the same reset-weighted pool as fresh
// requests, including the scheduler's single- and mixed-provider fast paths.
func TestResetWeightedPinnedAccounting(t *testing.T) {
	for _, mode := range []string{"single", "mixed", "affinity"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			a := resetTestAuth("pin-a", "codex", now, now.Add(time.Hour))
			b := resetTestAuth("pin-b", "codex", now, now.Add(time.Hour))
			if mode == "mixed" {
				b.Provider = "claude"
			}
			const model = "reset-pin-model"
			registerSchedulerModels(t, a.Provider, model, a.ID)
			registerSchedulerModels(t, b.Provider, model, b.ID)
			weighted := &WeightedRoundRobinSelector{ResetWeighted: true}
			scheduler := newSchedulerForTest(weighted, a, b)
			affinity := NewSessionAffinitySelector(weighted)
			defer affinity.Stop()
			pick := func(pinned bool) (*Auth, error) {
				opts := cliproxyexecutor.Options{}
				if pinned {
					opts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: b.ID}
				}
				switch mode {
				case "single":
					return scheduler.pickSingle(t.Context(), "codex", model, opts, nil)
				case "mixed":
					got, _, err := scheduler.pickMixed(t.Context(), []string{"codex", "claude"}, model, opts, nil)
					return got, err
				default:
					ctx := t.Context()
					candidates := []*Auth{a, b}
					if pinned {
						ctx = context.WithValue(ctx, weightedAccountingPoolKey{}, candidates)
						candidates = []*Auth{b}
					}
					return affinity.Pick(ctx, "codex", model, opts, candidates)
				}
			}
			for i := 0; i < 10; i++ {
				got, err := pick(true)
				if err != nil || got.ID != b.ID {
					t.Fatalf("pinned pick = %v, %v", got, err)
				}
			}
			for i := 0; i < 10; i++ {
				got, err := pick(false)
				if err != nil || got.ID != a.ID {
					t.Fatalf("compensating pick = %v, %v", got, err)
				}
			}
		})
	}
}

func burnTestAuth(id string, now time.Time, reset time.Time, usedPercent string) *Auth {
	a := resetTestAuth(id, "codex", now, reset)
	a.Quota.Signals["X-Codex-Secondary-Used-Percent"] = usedPercent
	return a
}

// Accounts that need the same burn rate to empty at their reset get the same
// weight: half a window over two days equals a full window over four.
func TestResetWeightedBurnsAtEqualRate(t *testing.T) {
	now := time.Now()
	half := burnTestAuth("half", now, now.Add(2*24*time.Hour), "50")
	full := burnTestAuth("full", now, now.Add(4*24*time.Hour), "0")
	spent := burnTestAuth("spent", now, now.Add(4*24*time.Hour), "75")
	weights := resetWeightVector([]*Auth{half, full, spent}, now)
	if weights["half"] != weights["full"] {
		t.Fatalf("equal burn rates weighted differently: %v", weights)
	}
	if got, want := weights["spent"]*4, weights["full"]; got < want-4 || got > want+4 {
		t.Fatalf("a quarter left should weigh a quarter: %v", weights)
	}
	exhausted := burnTestAuth("exhausted", now, now.Add(time.Hour), "100")
	if w := resetWeightVector([]*Auth{exhausted}, now)["exhausted"]; w != 1 {
		t.Fatalf("exhausted weight = %d, want the positive floor", w)
	}
}

// A reset credit expiring before the weekly reset pulls the deadline in: the
// window must be spent before the credit refills it, so that account takes
// most of the traffic. Only the soonest credit counts, and a credit expiring
// after the weekly reset changes nothing.
func TestResetWeightedSoonExpiringCreditDominates(t *testing.T) {
	now := time.Now()
	credit := burnTestAuth("credit-soon", now, now.Add(5*24*time.Hour), "0")
	plain := burnTestAuth("credit-none", now, now.Add(5*24*time.Hour), "0")
	late := burnTestAuth("credit-late", now, now.Add(5*24*time.Hour), "0")
	SetResetCreditExpiry(credit.ID, now.Add(2*time.Hour))
	SetResetCreditExpiry(late.ID, now.Add(20*24*time.Hour))
	t.Cleanup(func() {
		SetResetCreditExpiry(credit.ID, time.Time{})
		SetResetCreditExpiry(late.ID, time.Time{})
	})
	weights := resetWeightVector([]*Auth{credit, plain, late}, now)
	if weights["credit-late"] != weights["credit-none"] {
		t.Fatalf("credit after the weekly reset changed the weight: %v", weights)
	}
	if want := int64(100 * 168 / 2); weights["credit-soon"] != want {
		t.Fatalf("credit-soon weight = %d, want %d (full week over 2h)", weights["credit-soon"], want)
	}
	registerSchedulerModels(t, "codex", "credit-model", credit.ID, plain.ID)
	scheduler := newSchedulerForTest(&WeightedRoundRobinSelector{ResetWeighted: true}, credit, plain)
	counts := map[string]int{}
	for i := 0; i < 1000; i++ {
		got, err := scheduler.pickSingle(context.Background(), "codex", "credit-model", cliproxyexecutor.Options{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		counts[got.ID]++
	}
	if counts[credit.ID] < 970 || counts[plain.ID] == 0 {
		t.Fatalf("expiring credit did not dominate: %v", counts)
	}
}

func TestResetWeightedHorizonFloor(t *testing.T) {
	now := time.Now()
	a := burnTestAuth("floor", now, now.Add(30*time.Second), "0")
	if got, want := resetWeightVector([]*Auth{a}, now)["floor"], int64(100*7*24*60/5); got != want {
		t.Fatalf("weight = %d, want %d (5 minute floor)", got, want)
	}
	if ResetCreditExpiry("never-set", now) != (time.Time{}) {
		t.Fatal("unknown credential has a credit")
	}
	SetResetCreditExpiry("expired", now.Add(-time.Second))
	t.Cleanup(func() { SetResetCreditExpiry("expired", time.Time{}) })
	if !ResetCreditExpiry("expired", now).IsZero() {
		t.Fatal("expired credit still reported")
	}
}

func TestResetWeightedUsageSignals(t *testing.T) {
	now := time.Now()
	unknown := resetTestAuth("usage-unknown", "codex", now, now.Add(time.Hour))
	delete(unknown.Quota.Signals, "X-Codex-Secondary-Used-Percent")
	if w := resetWeightVector([]*Auth{unknown}, now)[unknown.ID]; w != resetWeightBaseline {
		t.Fatalf("unknown usage weight = %d, want baseline", w)
	}

	devin := resetTestAuth("usage-devin", "devin", now, now.Add(7*24*time.Hour))
	devin.Quota.Signals["weekly_quota_reset_at"] = now.Add(7 * 24 * time.Hour).Format(time.RFC3339)
	devin.Quota.Signals["weekly_quota_remaining_percent"] = "45%"
	if w := resetWeightVector([]*Auth{devin}, now)[devin.ID]; w < 44 || w > 45 {
		t.Fatalf("devin 45%% over a week = %d, want ~45", w)
	}

	// Two weekly windows: the remaining fraction must come from the window
	// whose reset is used, not from the first window listed.
	both := resetTestAuth("usage-both", "codex", now, now.Add(4*24*time.Hour))
	both.Quota.Signals["X-Codex-Secondary-Used-Percent"] = "50"
	both.Quota.Signals["X-Codex-Primary-Window-Minutes"] = "10080"
	both.Quota.Signals["X-Codex-Primary-Reset-At"] = strconv.FormatInt(now.Add(6*24*time.Hour).Unix(), 10)
	both.Quota.Signals["X-Codex-Primary-Used-Percent"] = "0"
	if w, want := resetWeightVector([]*Auth{both}, now)[both.ID], int64(87); w < want-1 || w > want+1 {
		t.Fatalf("mixed windows weight = %d, want %d (secondary: 50%% over 4 days)", w, want)
	}
}
