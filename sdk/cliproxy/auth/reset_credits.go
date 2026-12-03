package auth

import (
	"sync"
	"time"
)

// resetCreditExpiries holds, per credential ID, the expiry of the soonest
// applicable rate-limit reset credit. Only the soonest credit affects routing:
// it is the one whose unused window would be wasted first.
var resetCreditExpiries sync.Map // map[string]time.Time

// SetResetCreditExpiry records the soonest applicable reset-credit expiry for a
// credential. A zero time clears it.
func SetResetCreditExpiry(authID string, expiry time.Time) {
	if authID == "" {
		return
	}
	if expiry.IsZero() {
		resetCreditExpiries.Delete(authID)
		return
	}
	resetCreditExpiries.Store(authID, expiry)
}

// ResetCreditExpiry returns the soonest unexpired reset-credit expiry recorded
// for a credential, or the zero time.
func ResetCreditExpiry(authID string, now time.Time) time.Time {
	value, ok := resetCreditExpiries.Load(authID)
	if !ok {
		return time.Time{}
	}
	expiry, _ := value.(time.Time)
	if !expiry.After(now) {
		return time.Time{}
	}
	return expiry
}
