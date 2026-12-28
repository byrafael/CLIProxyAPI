package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// fakeCreditUpstream serves one account's reset credits. Consume spends the
// soonest available credit, as upstream does, and replays a known request ID
// as already_redeemed.
type fakeCreditUpstream struct {
	mu          sync.Mutex
	credits     []fakeCredit
	requestIDs  []string
	spent       []string
	omitCredits bool
	failList    bool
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
		if u.omitCredits {
			_, _ = w.Write([]byte(`{"available_count":1}`))
			return
		}
		if u.failList {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		body := []byte(`{"credits":[]}`)
		add := func(id, resetType, status string, expiresAt time.Time, supported bool) {
			item := []byte(`{}`)
			item, _ = ojson.SetBytes(item, "id", id)
			item, _ = ojson.SetBytes(item, "reset_type", resetType)
			item, _ = ojson.SetBytes(item, "status", status)
			item, _ = ojson.SetBytes(item, "expires_at", expiresAt.UTC().Format(time.RFC3339Nano))
			item, _ = ojson.SetBytes(item, "is_supported_by_plan", supported)
			body, _ = ojson.SetRawBytes(body, "credits.-1", item)
		}
		for _, c := range u.credits {
			add(c.id, "codex_rate_limits", c.status, c.expiresAt, true)
		}
		// An unsupported credit and another reset type must be ignored.
		add("other", "something_else", "available", time.Now().Add(time.Minute), true)
		add("unsupported", "codex_rate_limits", "available", time.Now().Add(time.Minute), false)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/consume", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requestID := ojson.GetBytes(raw, "redeem_request_id").String()
		u.mu.Lock()
		defer u.mu.Unlock()
		for _, seen := range u.requestIDs {
			if seen == requestID {
				_, _ = w.Write([]byte(`{"code":"already_redeemed"}`))
				return
			}
		}
		u.requestIDs = append(u.requestIDs, requestID)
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
		_, _ = w.Write([]byte(`{"code":"reset"}`))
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

// Upstream can keep listing a spent credit as available. The locally redeemed
// credit must not block the next one or keep steering routing.
func TestResetCreditLaggingListDoesNotBlockLaterCredits(t *testing.T) {
	start := time.Now()
	clock := &testClock{t: start.Add(100 * time.Second)}
	upstream := &fakeCreditUpstream{credits: []fakeCredit{
		{id: "soon", expiresAt: start.Add(2 * time.Minute), status: "available"},
		{id: "next", expiresAt: start.Add(time.Hour), status: "available"},
	}}
	r, _ := newTestRedeemer(t, upstream, clock, "30s")
	r.step(context.Background())
	upstream.mu.Lock()
	upstream.credits[0].status = "available" // lag: spent credit listed again
	upstream.mu.Unlock()
	if got := coreauth.ResetCreditExpiry("codex-a", clock.t); got.Sub(start.Add(time.Hour)).Abs() > time.Millisecond {
		t.Fatalf("routing deadline = %s, want the next credit", got)
	}
	clock.t = start.Add(time.Hour - 20*time.Second)
	r.step(context.Background())
	// "next" is due; the fake spends the soonest available, which the lag
	// still reports as "soon", but the redeemer must have attempted a consume.
	upstream.mu.Lock()
	attempts := len(upstream.requestIDs)
	upstream.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("consume attempts = %d, want 2 (later credit not blocked)", attempts)
	}
}

func TestResetCreditIncompleteResponseKeepsKnownCredits(t *testing.T) {
	start := time.Now()
	clock := &testClock{t: start}
	upstream := &fakeCreditUpstream{credits: []fakeCredit{{id: "c", expiresAt: start.Add(time.Hour), status: "available"}}}
	r, _ := newTestRedeemer(t, upstream, clock, "30s")
	r.step(context.Background())
	upstream.omitCredits = true
	clock.t = start.Add(11 * time.Minute)
	r.step(context.Background())
	if got := coreauth.ResetCreditExpiry("codex-a", clock.t); got.IsZero() {
		t.Fatal("a response without a credits list erased the known credit")
	}
}

func TestResetCreditFailedReadRetriesSoon(t *testing.T) {
	clock := &testClock{t: time.Now()}
	upstream := &fakeCreditUpstream{failList: true}
	r, _ := newTestRedeemer(t, upstream, clock, "30s")
	if wait := r.step(context.Background()); wait != codexResetCreditsFailedRetry {
		t.Fatalf("wait after failed read = %s, want %s", wait, codexResetCreditsFailedRetry)
	}
}

func TestAuthLabelStripsControlCharacters(t *testing.T) {
	got := authLabel(&coreauth.Auth{ID: "id", Label: "a@example.com\n[2026-01-01] [info ] forged"})
	if got != "a@example.com[2026-01-01] [info ] forged" {
		t.Fatalf("label = %q", got)
	}
	if got := authLabel(&coreauth.Auth{ID: "id", Label: "a\u2028b\u0085c\u2029"}); got != "abc" {
		t.Fatalf("unicode separators kept: %q", got)
	}
	if got := authLabel(&coreauth.Auth{ID: "codex-id", Label: "\x01\x02"}); got != "codex-id" {
		t.Fatalf("control-only label = %q, want the ID", got)
	}
}
