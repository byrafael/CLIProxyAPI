package auth

import (
	"math"
	"strconv"
	"strings"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// AttributeFilePriority marks priority values inherited from a physical auth file.
const AttributeFilePriority = "file_priority"

func authEmail(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if email, ok := auth.Metadata["email"].(string); ok && strings.TrimSpace(email) != "" {
		return email
	}
	return auth.Attributes["email"]
}

func effectiveAuthPriority(auth *Auth, now time.Time) int {
	if auth == nil {
		return 0
	}
	return effectiveAuthPriorityWithRules(auth, now, auth.routingPriorityRules)
}

func effectiveAuthPriorityWithRules(auth *Auth, now time.Time, rules []internalconfig.RoutingPriorityRule) int {
	base := CandidatePriority(func() map[string]string {
		if auth == nil {
			return nil
		}
		return auth.Attributes
	}())
	boost := 0
	for _, rule := range rules {
		if rule.PriorityBoost <= boost || !priorityRuleMatches(auth, rule) {
			continue
		}
		if rawExpiry := strings.TrimSpace(rule.ExpiresAt); rawExpiry != "" {
			expiresAt, errParse := time.Parse(time.RFC3339, rawExpiry)
			if errParse != nil || !now.Before(expiresAt) {
				continue
			}
		}
		boost = rule.PriorityBoost
	}
	if boost <= 0 {
		return base
	}
	if base > math.MaxInt-boost {
		return math.MaxInt
	}
	return base + boost
}

func priorityRuleMatches(auth *Auth, rule internalconfig.RoutingPriorityRule) bool {
	if auth == nil {
		return false
	}
	if provider := strings.TrimSpace(rule.Provider); provider != "" && !strings.EqualFold(canonicalSchedulingProvider(provider), canonicalSchedulingProvider(executorKeyFromAuth(auth))) {
		return false
	}
	if email := strings.TrimSpace(rule.Email); email != "" && !strings.EqualFold(email, strings.TrimSpace(authEmail(auth))) {
		return false
	}
	return strings.TrimSpace(rule.Provider) != "" || strings.TrimSpace(rule.Email) != ""
}

func cloneRoutingPriorityRules(rules []internalconfig.RoutingPriorityRule) []internalconfig.RoutingPriorityRule {
	if len(rules) == 0 {
		return nil
	}
	return append([]internalconfig.RoutingPriorityRule(nil), rules...)
}

func applyRoutingPriorityRules(auth *Auth, rules []internalconfig.RoutingPriorityRule) {
	if auth == nil {
		return
	}
	auth.routingPriorityRules = cloneRoutingPriorityRules(rules)
}

func (m *Manager) routingPriorityRulesSnapshot() []internalconfig.RoutingPriorityRule {
	if m == nil {
		return nil
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		return nil
	}
	return cloneRoutingPriorityRules(cfg.Routing.PriorityRules)
}

// ApplyAuthPriorityMetadata copies a valid file priority into an auth's metadata and routing attributes.
func ApplyAuthPriorityMetadata(auth *Auth, metadata map[string]any) {
	if auth == nil {
		return
	}
	delete(auth.Attributes, AttributeFilePriority)
	rawPriority, ok := metadata["priority"]
	if !ok {
		return
	}
	priority := ""
	switch value := rawPriority.(type) {
	case float64:
		priority = strconv.Itoa(int(value))
	case string:
		priority = strings.TrimSpace(value)
		if _, errAtoi := strconv.Atoi(priority); errAtoi != nil {
			return
		}
	default:
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["priority"] = rawPriority
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["priority"] = priority
	auth.Attributes[AttributeFilePriority] = "true"
}
