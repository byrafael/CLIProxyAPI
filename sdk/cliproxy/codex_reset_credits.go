package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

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
	codexResetCreditsRetryDelay      = 5 * time.Second
	codexResetCreditsMinWait         = time.Second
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
// a credit when it enters its own lead window before expiry. Upstream consumes
// a credit per account without naming one, so a redemption only happens while
// the soonest credit is about to expire; later credits are never touched early.
type codexResetCreditRedeemer struct {
	manager    quotaRecheckManager
	cfg        func() *config.Config
	listURL    string
	consumeURL string
	now        func() time.Time

	mu          sync.Mutex
	credits     map[string][]codexResetCredit // authID -> credits sorted by expiry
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

// step refreshes credits when due, redeems every credit inside its lead window,
// and returns how long to wait before the next step.
func (r *codexResetCreditRedeemer) step(ctx context.Context) time.Duration {
	now := r.now()
	r.mu.Lock()
	refreshDue := !now.Before(r.nextRefresh)
	r.mu.Unlock()
	if refreshDue {
		r.refreshAll(ctx)
		r.mu.Lock()
		r.nextRefresh = r.now().Add(r.refreshInterval())
		r.mu.Unlock()
	}
	lead := r.lead()
	if lead > 0 {
		for _, auth := range r.codexAuths() {
			if credit, due := r.dueCredit(auth.ID, r.now(), lead); due {
				r.redeem(ctx, auth, credit, lead)
			}
		}
	}
	return r.nextWait(r.now(), lead)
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

func (r *codexResetCreditRedeemer) refreshAll(ctx context.Context) {
	seen := make(map[string]struct{})
	for _, auth := range r.codexAuths() {
		seen[auth.ID] = struct{}{}
		if err := r.refresh(ctx, auth); err != nil {
			log.Debugf("codex reset credits: %s: %v", auth.ID, err)
		}
	}
	r.mu.Lock()
	for id := range r.credits {
		if _, ok := seen[id]; !ok {
			delete(r.credits, id)
			coreauth.SetResetCreditExpiry(id, time.Time{})
		}
	}
	r.mu.Unlock()
}

// refresh replaces one credential's credits with the upstream list.
func (r *codexResetCreditRedeemer) refresh(ctx context.Context, auth *coreauth.Auth) error {
	credits, err := r.fetch(ctx, auth)
	if err != nil {
		return err
	}
	now := r.now()
	r.mu.Lock()
	previous := len(r.credits[auth.ID])
	r.credits[auth.ID] = credits
	r.mu.Unlock()
	soonest := time.Time{}
	if len(credits) > 0 {
		soonest = credits[0].ExpiresAt
	}
	coreauth.SetResetCreditExpiry(auth.ID, soonest)
	if len(credits) != previous {
		if soonest.IsZero() {
			log.Infof("codex reset credits: %s has no applicable reset credits", authLabel(auth))
		} else {
			log.Infof("codex reset credits: %s has %d, soonest expires %s (auto-redeem at %s)",
				authLabel(auth), len(credits), soonest.Format(time.RFC3339), r.redeemAtText(soonest, now))
		}
	}
	return nil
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

// dueCredit returns the soonest credit when it is inside its lead window and
// neither redeemed nor waiting for a retry.
func (r *codexResetCreditRedeemer) dueCredit(authID string, now time.Time, lead time.Duration) (codexResetCredit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, credit := range r.credits[authID] {
		if !credit.ExpiresAt.After(now) {
			continue
		}
		// Only the soonest unexpired credit can be due: upstream picks which
		// credit a consume spends, so redeeming while a later one is soonest
		// would spend it early.
		key := creditKey(authID, credit.ID)
		if _, done := r.redeemed[key]; done {
			return codexResetCredit{}, false
		}
		if now.Before(credit.ExpiresAt.Add(-lead)) || now.Before(r.nextAttempt[key]) {
			return codexResetCredit{}, false
		}
		return credit, true
	}
	return codexResetCredit{}, false
}

func (r *codexResetCreditRedeemer) redeem(ctx context.Context, auth *coreauth.Auth, credit codexResetCredit, lead time.Duration) {
	key := creditKey(auth.ID, credit.ID)
	fail := func(format string, args ...any) {
		r.mu.Lock()
		r.nextAttempt[key] = r.now().Add(codexResetCreditsRetryDelay)
		r.mu.Unlock()
		log.Warnf("codex reset credits: redeem for %s: "+format, append([]any{authLabel(auth)}, args...)...)
	}
	// Confirm against upstream that this credit is still the soonest and still
	// unspent; the operator may have redeemed it from the panel.
	if err := r.refresh(ctx, auth); err != nil {
		fail("refresh before redeem: %v", err)
		return
	}
	current, due := r.dueCredit(auth.ID, r.now(), lead)
	if !due || current.ID != credit.ID {
		return
	}
	code, err := r.consume(ctx, auth, credit)
	if err != nil {
		fail("%v", err)
		return
	}
	r.mu.Lock()
	r.redeemed[key] = struct{}{}
	delete(r.nextAttempt, key)
	r.mu.Unlock()
	log.Infof("codex reset credits: redeemed credit expiring %s for %s (%s)", credit.ExpiresAt.Format(time.RFC3339), authLabel(auth), code)
	if _, _, err := r.manager.ResetQuota(coreauth.WithSkipPersist(ctx), auth.ID); err != nil {
		log.Warnf("codex reset credits: clear quota cooldown for %s: %v", authLabel(auth), err)
	}
	if err := r.refresh(ctx, auth); err != nil {
		log.Debugf("codex reset credits: refresh after redeem %s: %v", auth.ID, err)
	}
}

// nextWait returns the time until the next refresh, credit due time or retry.
func (r *codexResetCreditRedeemer) nextWait(now time.Time, lead time.Duration) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.nextRefresh
	consider := func(at time.Time) {
		if at.Before(next) {
			next = at
		}
	}
	if lead > 0 {
		for authID, credits := range r.credits {
			for _, credit := range credits {
				if !credit.ExpiresAt.After(now) {
					continue
				}
				key := creditKey(authID, credit.ID)
				if _, done := r.redeemed[key]; !done {
					due := credit.ExpiresAt.Add(-lead)
					if retry := r.nextAttempt[key]; retry.After(due) {
						due = retry
					}
					consider(due)
				}
				break // only the soonest unexpired credit can become due
			}
		}
	}
	wait := next.Sub(now)
	if wait < codexResetCreditsMinWait {
		wait = codexResetCreditsMinWait
	}
	return wait
}

func (r *codexResetCreditRedeemer) newRequest(ctx context.Context, auth *coreauth.Auth, method, url string, body io.Reader) (*http.Request, error) {
	token, _ := auth.Metadata["access_token"].(string)
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("no access token")
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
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

func (r *codexResetCreditRedeemer) do(ctx context.Context, auth *coreauth.Auth, req *http.Request, out any) error {
	client := helps.NewProxyAwareHTTPClient(ctx, r.cfg(), auth, codexUsageProbeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s returned %d", req.URL.Path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, codexUsageMaxResponseLen)).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", req.URL.Path, err)
	}
	return nil
}

// fetch lists the credential's available, plan-supported Codex reset credits,
// sorted by expiry. The filter matches the management panel's.
func (r *codexResetCreditRedeemer) fetch(ctx context.Context, auth *coreauth.Auth) ([]codexResetCredit, error) {
	req, err := r.newRequest(ctx, auth, http.MethodGet, r.listURL, nil)
	if err != nil {
		return nil, err
	}
	var body struct {
		Credits []struct {
			ID                string `json:"id"`
			ResetType         string `json:"reset_type"`
			Status            string `json:"status"`
			ExpiresAt         string `json:"expires_at"`
			IsSupportedByPlan *bool  `json:"is_supported_by_plan"`
		} `json:"credits"`
	}
	if err := r.do(ctx, auth, req, &body); err != nil {
		return nil, err
	}
	now := r.now()
	var credits []codexResetCredit
	for _, item := range body.Credits {
		if item.ResetType != "codex_rate_limits" || item.Status != "available" {
			continue
		}
		if item.IsSupportedByPlan != nil && !*item.IsSupportedByPlan {
			continue
		}
		expiresAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(item.ExpiresAt))
		if err != nil || !expiresAt.After(now) {
			continue
		}
		credits = append(credits, codexResetCredit{ID: item.ID, ExpiresAt: expiresAt})
	}
	sort.Slice(credits, func(i, j int) bool { return credits[i].ExpiresAt.Before(credits[j].ExpiresAt) })
	return credits, nil
}

func (r *codexResetCreditRedeemer) consume(ctx context.Context, auth *coreauth.Auth, credit codexResetCredit) (string, error) {
	requestID := uuid.NewSHA1(codexResetCreditRedeemNamespace, []byte(creditKey(auth.ID, credit.ID))).String()
	payload, err := json.Marshal(map[string]string{"redeem_request_id": requestID})
	if err != nil {
		return "", err
	}
	req, err := r.newRequest(ctx, auth, http.MethodPost, r.consumeURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := r.do(ctx, auth, req, &body); err != nil {
		return "", err
	}
	if body.Code != "reset" && body.Code != "already_redeemed" {
		return "", fmt.Errorf("consume not confirmed (code %q)", body.Code)
	}
	return body.Code, nil
}

func creditKey(authID, creditID string) string {
	return authID + "/" + creditID
}

func authLabel(auth *coreauth.Auth) string {
	if label := strings.TrimSpace(auth.Label); label != "" {
		return label
	}
	return auth.ID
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
