package cliproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	codexResetCreditsURL        = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	codexResetCreditsConsumeURL = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
	// codexResetCreditsUserAgent matches the Codex client the management panel presents.
	codexResetCreditsUserAgent       = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"
	codexResetCreditsDefaultInterval = 10 * time.Minute
	codexResetCreditsFailedRetry     = 30 * time.Second
	codexResetCreditsRetryDelay      = 5 * time.Second
	codexResetCreditsMinWait         = time.Second
	codexResetCreditsConcurrency     = 8
)

// codexResetCreditRedeemNamespace derives a stable redeem_request_id per credit,
// so a retry or a restart replays the same redemption instead of spending
// another credit; upstream answers a replay with already_redeemed.
var codexResetCreditRedeemNamespace = uuid.MustParse("2f1b8f5e-6c1d-4f7e-9a0b-3c2d1e4f5a6b")

type codexResetCredit struct {
	ID        string
	ExpiresAt time.Time
}

// codexResetCreditRedeemer reads each Codex credential's rate-limit reset
// credits, publishes the soonest expiry to reset-weighted routing, and redeems
// a credit when it enters its own lead window before expiry.
//
// Upstream consumes a credit per account without naming one. The redeemer
// therefore consumes only while the soonest credit is inside its lead window,
// and re-reads the list immediately before consuming. A redemption made from
// the management panel between that re-read and the consume can still let
// upstream spend the next credit; the API offers no way to close that window.
type codexResetCreditRedeemer struct {
	manager    quotaRecheckManager
	cfg        func() *config.Config
	listURL    string
	consumeURL string
	now        func() time.Time

	mu          sync.Mutex
	credits     map[string][]codexResetCredit // authID -> upstream credits sorted by expiry
	nextRefresh time.Time
	nextAttempt map[string]time.Time // credit key -> earliest retry
	redeemed    map[string]struct{}  // credit keys redeemed by this process
}

func newCodexResetCreditRedeemer(manager quotaRecheckManager, cfg func() *config.Config) *codexResetCreditRedeemer {
	return &codexResetCreditRedeemer{
		manager:     manager,
		cfg:         cfg,
		listURL:     codexResetCreditsURL,
		consumeURL:  codexResetCreditsConsumeURL,
		now:         time.Now,
		credits:     make(map[string][]codexResetCredit),
		nextAttempt: make(map[string]time.Time),
		redeemed:    make(map[string]struct{}),
	}
}

func (r *codexResetCreditRedeemer) refreshInterval() time.Duration {
	if interval := codexQuotaRecheckInterval(r.cfg()); interval > 0 {
		return interval
	}
	return codexResetCreditsDefaultInterval
}

func (r *codexResetCreditRedeemer) lead() time.Duration {
	cfg := r.cfg()
	if cfg == nil {
		return config.DefaultResetCreditAutoRedeemLead
	}
	return cfg.Routing.EffectiveResetCreditAutoRedeemLead()
}

func (r *codexResetCreditRedeemer) run(ctx context.Context) {
	for {
		wait := r.step(ctx)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// step redeems every credit inside its lead window, refreshes credits when
// due, and returns how long to wait before the next step. Redemption runs
// before the sweep so a slow sweep cannot delay a credit past its expiry; each
// redemption re-reads its own account first.
func (r *codexResetCreditRedeemer) step(ctx context.Context) time.Duration {
	lead := r.lead()
	r.redeemDue(ctx, lead)
	r.mu.Lock()
	refreshDue := !r.now().Before(r.nextRefresh)
	r.mu.Unlock()
	if refreshDue {
		failed := r.refreshAll(ctx)
		next := r.refreshInterval()
		if failed > 0 && next > codexResetCreditsFailedRetry {
			next = codexResetCreditsFailedRetry
		}
		r.mu.Lock()
		r.nextRefresh = r.now().Add(next)
		r.mu.Unlock()
		// A credit discovered by this sweep may already be inside its window.
		r.redeemDue(ctx, lead)
	}
	return r.nextWait(r.now(), lead)
}

func (r *codexResetCreditRedeemer) redeemDue(ctx context.Context, lead time.Duration) {
	if lead <= 0 {
		return
	}
	for _, auth := range r.codexAuths() {
		if credit, due := r.dueCredit(auth.ID, r.now(), lead); due {
			r.redeem(ctx, auth, credit, lead)
		}
	}
}

func (r *codexResetCreditRedeemer) codexAuths() []*coreauth.Auth {
	var auths []*coreauth.Auth
	for _, auth := range r.manager.List() {
		if auth == nil || auth.Disabled || !strings.EqualFold(auth.Provider, codexProviderKey) {
			continue
		}
		auths = append(auths, auth)
	}
	return auths
}

// activeAuth reports whether the credential is still managed and enabled.
func (r *codexResetCreditRedeemer) activeAuth(authID string) bool {
	for _, auth := range r.codexAuths() {
		if auth.ID == authID {
			return true
		}
	}
	return false
}

// refreshAll re-reads every Codex credential concurrently and returns the
// number of credentials whose read failed.
func (r *codexResetCreditRedeemer) refreshAll(ctx context.Context) int {
	auths := r.codexAuths()
	var (
		wg     sync.WaitGroup
		failMu sync.Mutex
		failed int
	)
	limit := make(chan struct{}, codexResetCreditsConcurrency)
	for _, auth := range auths {
		wg.Add(1)
		limit <- struct{}{}
		go func(auth *coreauth.Auth) {
			defer wg.Done()
			defer func() { <-limit }()
			if err := r.refresh(ctx, auth); err != nil {
				failMu.Lock()
				failed++
				failMu.Unlock()
				log.WithFields(log.Fields{"account": authLabel(auth), "error": err.Error()}).Warnf("codex reset credits: read for %s failed, retrying in %s: %v", authLabel(auth), codexResetCreditsFailedRetry, err)
			}
		}(auth)
	}
	wg.Wait()
	seen := make(map[string]struct{}, len(auths))
	for _, auth := range auths {
		seen[auth.ID] = struct{}{}
	}
	r.mu.Lock()
	for id := range r.credits {
		if _, ok := seen[id]; !ok {
			delete(r.credits, id)
			coreauth.SetResetCreditExpiry(id, time.Time{})
		}
	}
	r.mu.Unlock()
	return failed
}

// refresh replaces one credential's credits with the upstream list and
// republishes its routing deadline.
func (r *codexResetCreditRedeemer) refresh(ctx context.Context, auth *coreauth.Auth) error {
	credits, err := r.fetch(ctx, auth)
	if err != nil {
		return err
	}
	r.mu.Lock()
	previous := r.pendingLocked(auth.ID, r.now())
	r.credits[auth.ID] = credits
	pending := r.pendingLocked(auth.ID, r.now())
	r.mu.Unlock()
	soonest := r.publish(auth.ID)
	if len(pending) != len(previous) {
		fields := log.Fields{"account": authLabel(auth), "credits": len(pending)}
		if !soonest.IsZero() {
			fields["soonest_expiry"] = soonest.Format(time.RFC3339)
			fields["auto_redeem_at"] = r.redeemAtText(soonest, r.now())
		}
		summary := "none"
		if !soonest.IsZero() {
			summary = fmt.Sprintf("soonest expires %s, auto-redeem at %s", fields["soonest_expiry"], fields["auto_redeem_at"])
		}
		log.WithFields(fields).Infof("codex reset credits: %s has %d (%s)", authLabel(auth), len(pending), summary)
	}
	return nil
}

// pendingLocked returns the unexpired credits this process has not redeemed.
// Upstream can keep listing a credit as available for a while after it is
// spent; skipping it lets later credits become due and keeps routing from
// treating it as an expiring opportunity.
func (r *codexResetCreditRedeemer) pendingLocked(authID string, now time.Time) []codexResetCredit {
	var pending []codexResetCredit
	for _, credit := range r.credits[authID] {
		if !credit.ExpiresAt.After(now) {
			continue
		}
		if _, done := r.redeemed[creditKey(authID, credit.ID)]; done {
			continue
		}
		pending = append(pending, credit)
	}
	return pending
}

// publish sets the routing deadline to the soonest pending credit.
func (r *codexResetCreditRedeemer) publish(authID string) time.Time {
	r.mu.Lock()
	pending := r.pendingLocked(authID, r.now())
	r.mu.Unlock()
	soonest := time.Time{}
	if len(pending) > 0 {
		soonest = pending[0].ExpiresAt
	}
	coreauth.SetResetCreditExpiry(authID, soonest)
	return soonest
}

func (r *codexResetCreditRedeemer) redeemAtText(expiry, now time.Time) string {
	lead := r.lead()
	if lead <= 0 {
		return "disabled"
	}
	at := expiry.Add(-lead)
	if at.Before(now) {
		at = now
	}
	return at.Format(time.RFC3339)
}

// dueCredit returns the soonest pending credit when it is inside its lead
// window and not waiting for a retry. Only the soonest can be due: upstream
// picks which credit a consume spends, so consuming while a later credit is
// soonest would spend it early.
func (r *codexResetCreditRedeemer) dueCredit(authID string, now time.Time, lead time.Duration) (codexResetCredit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pendingLocked(authID, now)
	if len(pending) == 0 {
		return codexResetCredit{}, false
	}
	credit := pending[0]
	if now.Before(credit.ExpiresAt.Add(-lead)) || now.Before(r.nextAttempt[creditKey(authID, credit.ID)]) {
		return codexResetCredit{}, false
	}
	return credit, true
}

func (r *codexResetCreditRedeemer) redeem(ctx context.Context, auth *coreauth.Auth, credit codexResetCredit, lead time.Duration) {
	key := creditKey(auth.ID, credit.ID)
	fields := log.Fields{"account": authLabel(auth), "credit_expiry": credit.ExpiresAt.Format(time.RFC3339)}
	fail := func(stage string, err error) {
		r.mu.Lock()
		r.nextAttempt[key] = r.now().Add(codexResetCreditsRetryDelay)
		r.mu.Unlock()
		log.WithFields(fields).WithField("stage", stage).WithError(err).Warnf("codex reset credits: redeem for %s (credit expiring %s) failed at %s, retrying in %s: %v", authLabel(auth), credit.ExpiresAt.Format(time.RFC3339), stage, codexResetCreditsRetryDelay, err)
	}
	// Confirm against upstream that this credit is still the soonest and still
	// unspent; the operator may have redeemed it from the panel.
	if err := r.refresh(ctx, auth); err != nil {
		fail("refresh", err)
		return
	}
	current, due := r.dueCredit(auth.ID, r.now(), lead)
	if !due || current.ID != credit.ID {
		return
	}
	if !r.activeAuth(auth.ID) {
		return
	}
	code, err := r.consume(ctx, auth, credit)
	if err != nil {
		fail("consume", err)
		return
	}
	r.mu.Lock()
	r.redeemed[key] = struct{}{}
	delete(r.nextAttempt, key)
	r.mu.Unlock()
	// Move routing off the spent credit before relying on the follow-up read.
	r.publish(auth.ID)
	log.WithFields(fields).WithField("outcome", code).Infof("codex reset credits: redeemed credit expiring %s for %s (%s)", credit.ExpiresAt.Format(time.RFC3339), authLabel(auth), code)
	// Persist the cleared cooldown so a restart does not restore it.
	if _, _, err := r.manager.ResetQuota(ctx, auth.ID); err != nil {
		log.WithFields(fields).WithError(err).Warnf("codex reset credits: clear quota cooldown for %s failed: %v", authLabel(auth), err)
	}
	if err := r.refresh(ctx, auth); err != nil {
		log.WithFields(fields).WithError(err).Debugf("codex reset credits: refresh after redeem for %s failed: %v", authLabel(auth), err)
	}
}

// nextWait returns the time until the next refresh, credit due time or retry.
func (r *codexResetCreditRedeemer) nextWait(now time.Time, lead time.Duration) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.nextRefresh
	if lead > 0 {
		for authID := range r.credits {
			pending := r.pendingLocked(authID, now)
			if len(pending) == 0 {
				continue
			}
			due := pending[0].ExpiresAt.Add(-lead)
			if retry := r.nextAttempt[creditKey(authID, pending[0].ID)]; retry.After(due) {
				due = retry
			}
			if due.Before(next) {
				next = due
			}
		}
	}
	wait := next.Sub(now)
	if wait < codexResetCreditsMinWait {
		wait = codexResetCreditsMinWait
	}
	return wait
}

func (r *codexResetCreditRedeemer) newRequest(ctx context.Context, auth *coreauth.Auth, method, url string, body []byte) (*http.Request, error) {
	token, _ := auth.Metadata["access_token"].(string)
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("no access token")
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", codexResetCreditsUserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accountID, _ := auth.Metadata["account_id"].(string); strings.TrimSpace(accountID) != "" {
		req.Header.Set("ChatGPT-Account-Id", accountID)
	}
	return req, nil
}

func (r *codexResetCreditRedeemer) do(ctx context.Context, auth *coreauth.Auth, req *http.Request) ([]byte, error) {
	client := helps.NewProxyAwareHTTPClient(ctx, r.cfg(), auth, codexUsageProbeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s returned %d", req.URL.Path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, codexUsageMaxResponseLen))
	if err != nil {
		return nil, err
	}
	if !ojson.ValidBytes(body) {
		return nil, fmt.Errorf("%s returned invalid JSON", req.URL.Path)
	}
	return body, nil
}

// fetch lists the credential's available, plan-supported Codex reset credits,
// sorted by expiry. The filter matches the management panel's. A response
// without a credits list is an error, so it cannot erase known credits.
func (r *codexResetCreditRedeemer) fetch(ctx context.Context, auth *coreauth.Auth) ([]codexResetCredit, error) {
	req, err := r.newRequest(ctx, auth, http.MethodGet, r.listURL, nil)
	if err != nil {
		return nil, err
	}
	body, err := r.do(ctx, auth, req)
	if err != nil {
		return nil, err
	}
	list := ojson.GetBytes(body, "credits")
	if !list.IsArray() {
		return nil, fmt.Errorf("reset credits response has no credits list")
	}
	now := r.now()
	var credits []codexResetCredit
	list.ForEach(func(_, item ojson.Result) bool {
		if item.Get("reset_type").String() != "codex_rate_limits" || item.Get("status").String() != "available" {
			return true
		}
		if supported := item.Get("is_supported_by_plan"); supported.Exists() && supported.Type == ojson.False {
			return true
		}
		expiresAt, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(item.Get("expires_at").String()))
		if errParse != nil || !expiresAt.After(now) {
			return true
		}
		credits = append(credits, codexResetCredit{ID: item.Get("id").String(), ExpiresAt: expiresAt})
		return true
	})
	sort.Slice(credits, func(i, j int) bool { return credits[i].ExpiresAt.Before(credits[j].ExpiresAt) })
	return credits, nil
}

func (r *codexResetCreditRedeemer) consume(ctx context.Context, auth *coreauth.Auth, credit codexResetCredit) (string, error) {
	requestID := uuid.NewSHA1(codexResetCreditRedeemNamespace, []byte(creditKey(auth.ID, credit.ID))).String()
	payload, err := ojson.SetBytes([]byte(`{}`), "redeem_request_id", requestID)
	if err != nil {
		return "", err
	}
	req, err := r.newRequest(ctx, auth, http.MethodPost, r.consumeURL, payload)
	if err != nil {
		return "", err
	}
	body, err := r.do(ctx, auth, req)
	if err != nil {
		return "", err
	}
	code := ojson.GetBytes(body, "code").String()
	if code != "reset" && code != "already_redeemed" {
		return "", fmt.Errorf("consume not confirmed (code %q)", code)
	}
	return code, nil
}

func creditKey(authID, creditID string) string {
	return authID + "/" + creditID
}

// authLabel names the account in log messages, with control characters and
// line or paragraph separators removed so a label cannot start a forged log
// line. It falls back to the credential ID when nothing printable is left.
func authLabel(auth *coreauth.Auth) string {
	clean := func(value string) string {
		return strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
				return -1
			}
			return r
		}, value))
	}
	if label := clean(auth.Label); label != "" {
		return label
	}
	return clean(auth.ID)
}

// startCodexResetCreditRedeemer launches the reset-credit loop when the service
// has an in-process auth manager.
func (s *Service) startCodexResetCreditRedeemer(ctx context.Context) {
	if s.coreManager == nil {
		return
	}
	redeemer := newCodexResetCreditRedeemer(s.coreManager, func() *config.Config {
		s.configUpdateMu.Lock()
		defer s.configUpdateMu.Unlock()
		return s.cfg
	})
	go redeemer.run(ctx)
}
