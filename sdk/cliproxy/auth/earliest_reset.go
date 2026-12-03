package auth

import (
	"context"
	"strconv"
	"strings"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// EarliestResetFirstSelector spends quota on the earliest weekly reset first.
// Explicit priorities, availability and transport preferences still take precedence.
// Missing, expired or observations older than 24 hours fall back to round-robin.
// Session affinity, when enabled, keeps existing bindings until failover.
type EarliestResetFirstSelector struct{ fallback RoundRobinSelector }

func (s *EarliestResetFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	var best *Auth
	var bestReset time.Time
	for _, candidate := range available {
		reset := weeklyQuotaReset(candidate, now)
		if !reset.IsZero() && (best == nil || reset.Before(bestReset) || (reset.Equal(bestReset) && candidate.ID < best.ID)) {
			best, bestReset = candidate, reset
		}
	}
	if best != nil {
		return best, nil
	}
	return s.fallback.Pick(ctx, provider, model, opts, available)
}

// weeklyQuotaReset reads only shared weekly limits. Short request limits and
// model-specific additional limits must not be mistaken for account renewals.
func weeklyQuotaReset(auth *Auth, now time.Time) time.Time {
	reset, _, _ := weeklyQuotaWindow(auth, now)
	return reset
}

// weeklyQuotaWindow returns the earliest upcoming shared weekly reset and,
// when the same window reports it, the unused fraction of that window.
// Observations older than 24 hours are ignored.
func weeklyQuotaWindow(auth *Auth, now time.Time) (reset time.Time, remaining float64, remainingKnown bool) {
	if auth == nil {
		return time.Time{}, 0, false
	}
	q := auth.Quota
	if q.ObservedAt.IsZero() || q.ObservedAt.After(now) || now.Sub(q.ObservedAt) > 24*time.Hour {
		return time.Time{}, 0, false
	}
	keep := func(candidate time.Time, fraction float64, known bool) {
		if candidate.After(now) && (reset.IsZero() || candidate.Before(reset)) {
			reset, remaining, remainingKnown = candidate, fraction, known
		}
	}
	parseFloat := func(raw string) (float64, bool) {
		value, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%")), 64)
		return value, err == nil
	}
	switch auth.Provider {
	case "codex":
		for _, window := range []string{"Primary", "Secondary"} {
			prefix := "X-Codex-" + window + "-"
			minutes, err := strconv.ParseInt(q.Signals[prefix+"Window-Minutes"], 10, 64)
			if err != nil || minutes != 10080 {
				continue
			}
			var candidate time.Time
			if epoch, err := strconv.ParseInt(q.Signals[prefix+"Reset-At"], 10, 64); err == nil && epoch > 0 {
				candidate = time.Unix(epoch, 0)
			} else if seconds, err := strconv.ParseInt(q.Signals[prefix+"Reset-After-Seconds"], 10, 64); err == nil && seconds >= 0 && seconds <= 7*24*60*60 {
				candidate = q.ObservedAt.Add(time.Duration(seconds) * time.Second)
			} else {
				continue
			}
			used, known := parseFloat(q.Signals[prefix+"Used-Percent"])
			keep(candidate, clampFraction(1-used/100), known)
		}
	case "claude":
		if epoch, err := strconv.ParseInt(q.Signals["Anthropic-Ratelimit-Unified-7d-Reset"], 10, 64); err == nil && epoch > 0 {
			used, known := parseFloat(q.Signals["Anthropic-Ratelimit-Unified-7d-Utilization"])
			keep(time.Unix(epoch, 0), clampFraction(1-used), known)
		}
	case "devin":
		if candidate, err := time.Parse(time.RFC3339, q.Signals["weekly_quota_reset_at"]); err == nil {
			left, known := parseFloat(q.Signals["weekly_quota_remaining_percent"])
			keep(candidate, clampFraction(left/100), known)
		}
	}
	return reset, remaining, remainingKnown
}

func (v *readyView) pickEarliestReset(predicate func(*scheduledAuth) bool, now time.Time) *scheduledAuth {
	var best *scheduledAuth
	var bestReset time.Time
	for _, entry := range v.flat {
		if entry == nil || entry.auth == nil || (predicate != nil && !predicate(entry)) {
			continue
		}
		reset := weeklyQuotaReset(entry.auth, now)
		if !reset.IsZero() && (best == nil || reset.Before(bestReset) || (reset.Equal(bestReset) && entry.auth.ID < best.auth.ID)) {
			best, bestReset = entry, reset
		}
	}
	if best != nil {
		return best
	}
	return v.pickRoundRobin(predicate)
}
