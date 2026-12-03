package cliproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// fakeCreditUpstream serves one account's reset credits. Consume spends the
// soonest available credit, as upstream does, and replays a known request ID
// as already_redeemed.
type fakeCreditUpstream struct {
	mu         sync.Mutex
	credits    []fakeCredit
	requestIDs []string
	spent      []string
}

type fakeCredit struct {
	id        string
	expiresAt time.Time
	status    string
}

func (u *fakeCreditUpstream) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/credits", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("ChatGPT-Account-Id") != "acct" {
			t.Errorf("missing credentials: %v", r.Header)
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		var items []map[string]any
		for _, c := range u.credits {
			items = append(items, map[string]any{
				"id": c.id, "reset_type": "codex_rate_limits", "status": c.status,
				"expires_at": c.expiresAt.UTC().Format(time.RFC3339Nano), "is_supported_by_plan": true,
			})
		}
		// An unsupported credit and another reset type must be ignored.
		items = append(items,
			map[string]any{"id": "other", "reset_type": "something_else", "status": "available", "expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339)},
			map[string]any{"id": "unsupported", "reset_type": "codex_rate_limits", "status": "available", "is_supported_by_plan": false, "expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339)},
		)
		_ = json.NewEncoder(w).Encode(map[string]any{"available_count": len(u.credits), "credits": items})
	})
	mux.HandleFunc("/consume", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RequestID string `json:"redeem_request_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		u.mu.Lock()
		defer u.mu.Unlock()
		for _, seen := range u.requestIDs {
			if seen == body.RequestID {
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "already_redeemed"})
				return
			}
		}
		u.requestIDs = append(u.requestIDs, body.RequestID)
		soonest := -1
		for i, c := range u.credits {
			if c.status == "available" && (soonest < 0 || c.expiresAt.Before(u.credits[soonest].expiresAt)) {
				soonest = i
			}
		}
		if soonest >= 0 {
			u.credits[soonest].status = "redeemed"
			u.spent = append(u.spent, u.credits[soonest].id)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "reset"})
	})
	return mux
}

func (u *fakeCreditUpstream) spentIDs() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.spent...)
}

type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func newTestRedeemer(t *testing.T, upstream *fakeCreditUpstream, clock *testClock, lead string) (*codexResetCreditRedeemer, *fakeRecheckManager) {
	t.Helper()
	server := httptest.NewServer(upstream.handler(t))
	t.Cleanup(server.Close)
	auth := &coreauth.Auth{ID: "codex-a", Label: "a@example.com", Provider: "codex", Status: coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "token", "account_id": "acct"}}
	t.Cleanup(func() { coreauth.SetResetCreditExpiry(auth.ID, time.Time{}) })
	manager := &fakeRecheckManager{auths: []*coreauth.Auth{auth}}
	cfg := &config.Config{}
	cfg.Routing.ResetCreditAutoRedeemLead = lead
	r := newCodexResetCreditRedeemer(manager, func() *config.Config { return cfg })
	r.listURL = server.URL + "/credits"
	r.consumeURL = server.URL + "/consume"
	r.now = clock.now
	return r, manager
}

// Two credits, expiring in 2 minutes and in 3 days: only the 2-minute credit is
// redeemed, inside its lead window, and the 3-day credit is untouched until its
// own lead window.
func TestResetCreditRedeemsOnlyTheExpiringCredit(t *testing.T) {
	start := time.Now()
	clock := &testClock{t: start}
	upstream := &fakeCreditUpstream{credits: []fakeCredit{
		{id: "soon", expiresAt: start.Add(2 * time.Minute), status: "available"},
		{id: "later", expiresAt: start.Add(3 * 24 * time.Hour), status: "available"},
	}}
	r, manager := newTestRedeemer(t, upstream, clock, "")

	wait := r.step(context.Background())
	if got := upstream.spentIDs(); len(got) != 0 {
		t.Fatalf("redeemed before the lead window: %v", got)
	}
	if want := 90 * time.Second; wait != want {
		t.Fatalf("wait = %s, want %s (2m expiry minus 30s lead)", wait, want)
	}
	if got := coreauth.ResetCreditExpiry("codex-a", clock.t); got.Sub(upstream.credits[0].expiresAt).Abs() > time.Millisecond {
		t.Fatalf("published expiry = %s, want the soonest credit", got)
	}

	clock.t = start.Add(95 * time.Second)
	r.step(context.Background())
	if got := upstream.spentIDs(); len(got) != 1 || got[0] != "soon" {
		t.Fatalf("spent = %v, want [soon]", got)
	}
	if len(manager.reset) != 1 {
		t.Fatalf("quota cooldown not cleared after redeem: %v", manager.reset)
	}

	// Time passes well past the first credit; the 3-day credit stays.
	for _, offset := range []time.Duration{2*time.Minute + time.Second, 10 * time.Minute, 2 * time.Hour, 2 * 24 * time.Hour} {
		clock.t = start.Add(offset)
		r.step(context.Background())
	}
	if got := upstream.spentIDs(); len(got) != 1 {
		t.Fatalf("later credit spent early: %v", got)
	}

	// Inside its own lead window it is redeemed too.
	clock.t = start.Add(3*24*time.Hour - 20*time.Second)
	r.step(context.Background())
	if got := upstream.spentIDs(); len(got) != 2 || got[1] != "later" {
		t.Fatalf("spent = %v, want [soon later]", got)
	}
}

// A restarted redeemer that sees a credit upstream has not yet marked spent
// replays the same request ID and does not spend another credit.
func TestResetCreditRedeemIsIdempotentAcrossRestarts(t *testing.T) {
	start := time.Now()
	clock := &testClock{t: start.Add(100 * time.Second)}
	upstream := &fakeCreditUpstream{credits: []fakeCredit{
		{id: "soon", expiresAt: start.Add(2 * time.Minute), status: "available"},
		{id: "later", expiresAt: start.Add(3 * 24 * time.Hour), status: "available"},
	}}
	first, _ := newTestRedeemer(t, upstream, clock, "30s")
	first.step(context.Background())
	// Upstream lags: the spent credit is listed as available again.
	upstream.mu.Lock()
	upstream.credits[0].status = "available"
	upstream.credits[1].status = "available"
	upstream.spent = nil
	upstream.mu.Unlock()

	second, _ := newTestRedeemer(t, upstream, clock, "30s")
	second.step(context.Background())
	if got := upstream.spentIDs(); len(got) != 0 {
		t.Fatalf("replay spent another credit: %v", got)
	}
}

func TestResetCreditAutoRedeemDisabled(t *testing.T) {
	start := time.Now()
	clock := &testClock{t: start.Add(100 * time.Second)}
	upstream := &fakeCreditUpstream{credits: []fakeCredit{{id: "soon", expiresAt: start.Add(2 * time.Minute), status: "available"}}}
	r, _ := newTestRedeemer(t, upstream, clock, "0s")
	r.step(context.Background())
	if got := upstream.spentIDs(); len(got) != 0 {
		t.Fatalf("disabled auto-redeem spent %v", got)
	}
	if got := coreauth.ResetCreditExpiry("codex-a", clock.t); got.IsZero() {
		t.Fatal("routing must still see the credit when auto-redeem is disabled")
	}
}

func TestEffectiveResetCreditAutoRedeemLead(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 30 * time.Second, "45s": 45 * time.Second, "0": 0, "-1s": 0, "bogus": 30 * time.Second} {
		if got := (config.RoutingConfig{ResetCreditAutoRedeemLead: raw}).EffectiveResetCreditAutoRedeemLead(); got != want {
			t.Errorf("%q: got %s, want %s", raw, got, want)
		}
	}
}
