package auth

import "regexp"

// Audit redaction (ADR-009, TP3 checklist §8.5): audit events, logs and
// support bundles must never record passwords, cookies, CSRF values,
// TOTP secrets, recovery codes, or raw verifier contents. The login,
// recovery and enrollment paths already write only IDs and action names
// to audit_events; these helpers are the safety net for any future
// caller that formats values into an audit field or log line.
//
// The patterns cover the secret formats this package actually produces:
// Argon2id PHC strings, the __Host- session cookie value, bearer tokens
// and CSRF header values. A TOTP code or recovery code on its own is not
// pattern-matched — six or sixty-four hex characters alone are not
// identifiable — so callers must never place a code in an audit field
// in the first place; AuditFieldsSafe is a check on the formats that
// can be recognised, not a licence to log codes.
var (
	phcPattern = regexp.MustCompile(`\$argon2id\$[^\s"']+`)
	// 64-hex session/CSRF token material after the cookie name.
	cookiePattern = regexp.MustCompile(`__Host-tong_session=[A-Za-z0-9_\-]{32,}`)
	bearerPattern = regexp.MustCompile(`(?i)Bearer [A-Za-z0-9_\-\.]{32,}`)
	csrfPattern   = regexp.MustCompile(`(?i)X-CSRF-Token:\s*[A-Za-z0-9_\-]{32,}`)
)

var secretPatterns = []*regexp.Regexp{phcPattern, cookiePattern, bearerPattern, csrfPattern}

// RedactSecrets replaces recognised secret material in s with
// "[redacted]". It is idempotent and leaves all other text unchanged.
func RedactSecrets(s string) string {
	for _, pattern := range secretPatterns {
		s = pattern.ReplaceAllString(s, "[redacted]")
	}
	return s
}

// ContainsSecretMaterial reports whether s carries any recognisable
// secret material that must never reach an audit event, log or bundle.
func ContainsSecretMaterial(s string) bool {
	for _, pattern := range secretPatterns {
		if pattern.MatchString(s) {
			return true
		}
	}
	return false
}

// AuditFieldsSafe reports whether every supplied audit field is free of
// recognisable secret material. Use it at audit-write boundaries: a
// false result must fail the write (or the test), never be logged.
func AuditFieldsSafe(fields ...string) bool {
	for _, field := range fields {
		if ContainsSecretMaterial(field) {
			return false
		}
	}
	return true
}
