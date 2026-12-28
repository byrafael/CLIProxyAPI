package auth

import (
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestApplyAuthPriorityMetadataClearsUntrustedFileMarker(t *testing.T) {
	for _, metadata := range []map[string]any{
		{},
		{"priority": "bad"},
	} {
		auth := &Auth{
			Attributes: map[string]string{"priority": "7", AttributeFilePriority: "true"},
			Metadata:   map[string]any{"priority": float64(7)},
		}
		ApplyAuthPriorityMetadata(auth, metadata)
		if _, inherited := auth.Attributes[AttributeFilePriority]; inherited {
			t.Errorf("source %v kept untrusted file priority marker", metadata)
		}
		if auth.Attributes["priority"] != "7" || auth.Metadata["priority"] != float64(7) {
			t.Errorf("source %v changed plugin priority %q/%v", metadata, auth.Attributes["priority"], auth.Metadata["priority"])
		}
	}
}

func TestApplyAuthPriorityMetadataIgnoresInvalidFilePriority(t *testing.T) {
	auth := &Auth{
		Attributes: map[string]string{"priority": "7"},
		Metadata:   map[string]any{"priority": float64(7)},
	}
	ApplyAuthPriorityMetadata(auth, map[string]any{"priority": "bad"})
	if auth.Attributes["priority"] != "7" || auth.Metadata["priority"] != float64(7) {
		t.Fatalf("priority = %q/%v, want 7/7", auth.Attributes["priority"], auth.Metadata["priority"])
	}
	if _, inherited := auth.Attributes[AttributeFilePriority]; inherited {
		t.Fatal("invalid file priority marked as inherited")
	}
}

func TestApplyAuthPriorityMetadataPreservesBuiltinNumericConversion(t *testing.T) {
	auth := &Auth{}
	ApplyAuthPriorityMetadata(auth, map[string]any{"priority": float64(1.5)})
	if got := auth.Attributes["priority"]; got != "1" {
		t.Errorf("priority attribute = %q, want truncated value 1", got)
	}
	if got := auth.Metadata["priority"]; got != float64(1.5) {
		t.Errorf("priority metadata = %v, want original value", got)
	}
}

func TestEffectiveAuthPriorityAppliesConfiguredTemporaryRule(t *testing.T) {
	expiresAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, email := range []string{"alice@example.com", "bob@example.com"} {
		auth := &Auth{
			Provider:   "codex",
			Attributes: map[string]string{"priority": "7"},
			Metadata:   map[string]any{"email": email},
		}
		rules := []internalconfig.RoutingPriorityRule{{Provider: "codex", Email: email, PriorityBoost: 1000, ExpiresAt: expiresAt}}
		if got, want := effectiveAuthPriorityWithRules(auth, time.Now(), rules), 1007; got != want {
			t.Fatalf("effective priority for %s = %d, want %d", email, got, want)
		}
	}
}

func TestEffectiveAuthPriorityIgnoresExpiredAndNonMatchingRules(t *testing.T) {
	auth := &Auth{
		Provider:   "codex",
		Attributes: map[string]string{"priority": "7"},
		Metadata:   map[string]any{"email": "alice@example.com"},
	}
	rules := []internalconfig.RoutingPriorityRule{{Provider: "codex", Email: "alice@example.com", PriorityBoost: 1000, ExpiresAt: "2020-01-01T00:00:00Z"}}
	if got, want := effectiveAuthPriorityWithRules(auth, time.Now(), rules), 7; got != want {
		t.Fatalf("expired effective priority = %d, want %d", got, want)
	}
	rules[0].Email = "other@example.com"
	if got, want := effectiveAuthPriorityWithRules(auth, time.Now(), rules), 7; got != want {
		t.Fatalf("non-target effective priority = %d, want %d", got, want)
	}
	auth.Provider = "claude"
	rules[0].Email = "alice@example.com"
	if got, want := effectiveAuthPriorityWithRules(auth, time.Now(), rules), 7; got != want {
		t.Fatalf("non-Codex effective priority = %d, want %d", got, want)
	}
}

func TestSchedulerRefreshesConfiguredPriorityRules(t *testing.T) {
	scheduler := newAuthScheduler(&WeightedRoundRobinSelector{})
	auth := &Auth{
		ID:       "codex-account",
		Provider: "codex",
		Attributes: map[string]string{
			"priority": "7",
		},
		Metadata: map[string]any{"email": "alice@example.com"},
	}
	scheduler.upsertAuth(auth)
	scheduler.setPriorityRules([]internalconfig.RoutingPriorityRule{{
		Provider:      "codex",
		Email:         "alice@example.com",
		PriorityBoost: 1000,
		ExpiresAt:     time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}})
	meta := scheduler.providers["codex"].auths[auth.ID]
	if meta == nil || meta.priority != 1007 {
		t.Fatalf("scheduled priority = %#v, want 1007", meta)
	}
}
