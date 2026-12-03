package auth

import "time"

const (
	// resetWeightBaseline is the factor for a full weekly window that resets in
	// seven days, and for credentials without usable quota observations.
	resetWeightBaseline = 100
	// resetWeightHorizonFloor bounds the factor as a deadline approaches.
	resetWeightHorizonFloor = 5 * time.Minute
	resetWeightWeek         = 7 * 24 * time.Hour
)

// resetWeightVector weights each credential by the rate that would spend its
// remaining weekly quota exactly by its deadline, so every account empties at
// the moment it renews. The deadline is the weekly reset, or the soonest
// applicable reset-credit expiry when that comes first: a credit refills the
// window, so quota left in it at expiry is wasted. Configured capacity weights
// still multiply the result. Unknown, stale and expired observations receive
// the baseline factor so they stay in rotation and refresh their signals.
func resetWeightVector(auths []*Auth, now time.Time) map[string]int64 {
	weights := make(map[string]int64, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		weight := authWeight(auth)
		if weight <= 0 {
			continue
		}
		weights[auth.ID] = saturatingMulInt64(weight, resetWeightFactor(auth, now))
	}
	return weights
}

// resetWeightFactor returns the burn-rate factor in hundredths of the baseline.
// The remaining fraction and the reset come from the same weekly window. When
// the remaining quota is unknown the factor stays at the baseline, so missing
// usage never earns extra traffic.
func resetWeightFactor(auth *Auth, now time.Time) int64 {
	deadline, remaining, known := weeklyQuotaWindow(auth, now)
	if !known {
		return resetWeightBaseline
	}
	if credit := ResetCreditExpiry(auth.ID, now); !credit.IsZero() && credit.Before(deadline) {
		deadline = credit
	}
	horizon := deadline.Sub(now)
	if horizon > resetWeightWeek {
		horizon = resetWeightWeek
	}
	if horizon < resetWeightHorizonFloor {
		horizon = resetWeightHorizonFloor
	}
	factor := int64(float64(resetWeightBaseline) * remaining * float64(resetWeightWeek) / float64(horizon))
	if factor < 1 {
		// Keep a positive weight: exhausted credentials leave the pool through
		// their quota cooldown, not through the weight.
		factor = 1
	}
	return factor
}

func clampFraction(value float64) float64 {
	switch {
	case value < 0:
		return 0
	case value > 1:
		return 1
	default:
		return value
	}
}

func saturatingMulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if a > maxInt64/b {
		return maxInt64
	}
	return a * b
}

func scheduledResetWeights(entries []*scheduledAuth, predicate func(*scheduledAuth) bool, now time.Time) map[string]int64 {
	auths := make([]*Auth, 0, len(entries))
	for _, entry := range entries {
		if entry != nil && entry.auth != nil && (predicate == nil || predicate(entry)) {
			auths = append(auths, entry.auth)
		}
	}
	return resetWeightVector(auths, now)
}
