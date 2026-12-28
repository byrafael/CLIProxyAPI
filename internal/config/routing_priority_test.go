package config

import "testing"

func TestParseConfigBytesRejectsMalformedRoutingPriorityExpiry(t *testing.T) {
	_, err := ParseConfigBytes([]byte(`config-version: 8
routing:
  priority-rules:
  - provider: codex
    email: alice@example.com
    priority-boost: 1000
    expires-at: tomorrow
`))
	if err == nil {
		t.Fatal("ParseConfigBytes accepted malformed routing priority expiry")
	}
}

func TestRoutingPriorityRuleValidateRequiresMatchAndPositiveBoost(t *testing.T) {
	for name, rule := range map[string]RoutingPriorityRule{
		"no match":       {PriorityBoost: 1},
		"zero boost":     {Email: "alice@example.com"},
		"negative boost": {Email: "alice@example.com", PriorityBoost: -1},
	} {
		t.Run(name, func(t *testing.T) {
			if err := rule.Validate(); err == nil {
				t.Fatalf("Validate(%+v) returned nil", rule)
			}
		})
	}
}
