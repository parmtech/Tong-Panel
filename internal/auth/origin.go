package auth

import (
	"net/http"
	"net/url"
	"strings"
)

// ValidateConfiguredOrigin enforces the exact-Origin rule for
// cookie-authenticated mutations against a configured public origin
// (ADR-009, TP3 checklist §6.3): the request must carry exactly one
// Origin header, it must be HTTPS, and it must match the configured
// origin exactly — same scheme, same host, no userinfo, path, query or
// fragment. Missing, duplicate, mismatched, non-HTTPS, or padded origins
// are all denied. The request must have arrived over TLS: the panel
// never takes a proxy's word for HTTPS (see internal/api sameTLSOrigin).
//
// allowedOrigin is the operator-configured public origin, e.g.
// "https://panel.example.com". Use ParseConfiguredOrigin to validate
// the configured value itself before serving.
func ValidateConfiguredOrigin(allowedOrigin string, r *http.Request) bool {
	if r == nil || r.TLS == nil {
		return false
	}
	allowed, err := ParseConfiguredOrigin(allowedOrigin)
	if err != nil {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	raw := origins[0]
	if raw == "" || raw != strings.TrimSpace(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	return "https://"+strings.ToLower(u.Host) == allowed
}
