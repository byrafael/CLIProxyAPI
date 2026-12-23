package auth

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// AttributeFilePriority marks priority values inherited from a physical auth file.
const AttributeFilePriority = "file_priority"

const (
	codexPriorityBoost       = 1000
	codexPriorityBoostUntil  = "2027-01-07T00:00:00Z"
	codexPriorityBoostEmails = "rrobles@musclepoints.com,andreasr@musclepoints.com"
)

var codexPriorityBoostExpiry = mustParsePriorityBoostExpiry(codexPriorityBoostUntil)

func mustParsePriorityBoostExpiry(raw string) time.Time {
	expiry, errParse := time.Parse(time.RFC3339, raw)
	if errParse != nil {
		panic("invalid Codex priority boost expiry: " + errParse.Error())
	}
	return expiry
}

func isTemporaryCodexPriorityAccount(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	for _, email := range strings.Split(codexPriorityBoostEmails, ",") {
		if strings.EqualFold(strings.TrimSpace(authEmail(auth)), strings.TrimSpace(email)) {
			return true
		}
	}
	return false
}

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
	base := CandidatePriority(authAttributes(auth))
	if !now.Before(codexPriorityBoostExpiry) || !isTemporaryCodexPriorityAccount(auth) {
		return base
	}
	if base > math.MaxInt-codexPriorityBoost {
		return math.MaxInt
	}
	return base + codexPriorityBoost
}

func authAttributes(auth *Auth) map[string]string {
	if auth == nil {
		return nil
	}
	return auth.Attributes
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
