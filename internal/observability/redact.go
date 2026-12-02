package observability

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	redactedPlaceholder = "[redacted]"
	defaultRedactLimit  = 8192
	minCredentialLength = 6
)

var (
	credMu      sync.RWMutex
	credentials []string
)

// RegisterCredentials adds secrets to the package-level redaction registry so
// RedactText and RedactingExporter replace them before any telemetry export.
func RegisterCredentials(secrets ...string) {
	credMu.Lock()
	defer credMu.Unlock()

	changed := false
	next := append([]string(nil), credentials...)
	for _, s := range secrets {
		if len(s) < minCredentialLength {
			continue
		}
		if !slices.Contains(next, s) {
			next = append(next, s)
			changed = true
		}
	}
	if !changed {
		return
	}
	slices.SortFunc(next, func(a, b string) int {
		if order := cmp.Compare(len(b), len(a)); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	credentials = next
}

// ResetCredentials clears the package-level credential registry.
func ResetCredentials() {
	credMu.Lock()
	defer credMu.Unlock()
	credentials = nil
}

func snapshotCredentials(extra []string) []string {
	credMu.RLock()
	base := credentials
	credMu.RUnlock()

	if len(extra) == 0 {
		return base
	}
	combined := make([]string, 0, len(base)+len(extra))
	combined = append(combined, base...)
	for _, s := range extra {
		if len(s) >= minCredentialLength && !slices.Contains(combined, s) {
			combined = append(combined, s)
		}
	}
	slices.SortFunc(combined, func(a, b string) int {
		if order := cmp.Compare(len(b), len(a)); order != 0 {
			return order
		}
		return cmp.Compare(a, b)
	})
	return combined
}

var redactPatterns = []*regexp.Regexp{
	// URLs (including embedded credentials, query tokens, or database DSNs).
	regexp.MustCompile(`(?i)(?:https?|postgres(?:ql)?|rediss?|amqps?)://[^\s<>"']+`),
	// Cookie headers and assignments.
	regexp.MustCompile(`(?i)\b(?:cookies?|set-cookie)["']?\s*[:=]\s*[^\r\n]+`),
	// Bearer and Basic authorization headers.
	regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]+`),
	// Key/value credential assignments.
	regexp.MustCompile(`(?i)\b(?:authorization|password|passphrase|api[_ -]?key|access[_ -]?token|refresh[_ -]?token|secret|token)["']?\s*[:=]\s*["']?[^\s"',;]+`),
	// Email addresses.
	regexp.MustCompile(`\b[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}\b`),
	// Provider API keys (Anthropic before OpenAI so sk-ant- matches as one token).
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{12,}\b`),
	regexp.MustCompile(`\b(?:sk-(?:proj-)?[A-Za-z0-9_-]{16,}|AIza[A-Za-z0-9_-]{20,})\b`),
	regexp.MustCompile(`\bvck_[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{16,})\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
	// JSON Web Tokens.
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`),
	// 128+ character opaque blobs (e.g. PEM fragments, session tokens, base64 payloads).
	regexp.MustCompile(`[A-Za-z0-9_+/=-]{128,}`),
}

// RedactText scrubs registered credentials, secrets, URLs, auth headers,
// emails, provider API keys, JWTs, and long opaque blobs, preserving valid
// UTF-8 and truncating cleanly at limit bytes.
func RedactText(value string, limit int) string {
	return redactTextWithExtra(value, limit, nil)
}

func redactTextWithExtra(value string, limit int, extra []string) string {
	value = strings.ToValidUTF8(value, "")
	for _, secret := range snapshotCredentials(extra) {
		value = strings.ReplaceAll(value, secret, redactedPlaceholder)
	}
	for _, pattern := range redactPatterns {
		value = pattern.ReplaceAllString(value, redactedPlaceholder)
	}
	maxLen := defaultRedactLimit
	if limit > 0 && limit < maxLen {
		maxLen = limit
	}
	return truncateUTF8(value, maxLen)
}

func truncateUTF8(value string, maxBytes int) string {
	if maxBytes <= 0 || len(value) <= maxBytes {
		return value
	}
	const ellipsis = "…"
	if maxBytes <= len(ellipsis) {
		out := value[:maxBytes]
		for len(out) > 0 && !utf8.ValidString(out) {
			out = out[:len(out)-1]
		}
		return out
	}
	cut := maxBytes - len(ellipsis)
	out := value[:cut]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out + ellipsis
}
