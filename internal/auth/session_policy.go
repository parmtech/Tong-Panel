// Package auth — production session policy (ADR-009, accepted design 2026-12-04
// under owner delegation; see docs/ADR-009-AUTHENTICATION.md).
//
// Decided session policy: 30-minute idle timeout and 12-hour absolute
// lifetime. This replaces the interim 30-minute absolute lifetime the
// internal login path used before the ADR-009 decision, and the 24-hour
// maximum the session stores previously allowed. Neither the 30-minute
// interim absolute nor 24 hours is "close enough": MaxSessionLifetime is
// the 12-hour absolute, and every issuer must cap the idle deadline at
// 30 minutes from last activity (or at absolute expiry, whichever is
// earlier).
//
// Nothing in this file exposes a public login route. The internal login,
// recovery and enrollment services remain trusted-caller-only; a public
// login endpoint still requires the ADR-009 acceptance items (smallest-VM
// KDF benchmark, custody design review, proxy/origin configuration, and a
// security review) and coordinator authorisation.
package auth

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// SessionIdleTimeout is the decided idle expiry: a session unused for
// 30 minutes is revoked on next use and can never be revived.
const SessionIdleTimeout = 30 * time.Minute

// SessionAbsoluteLifetime is the decided absolute expiry: 12 hours from
// issue, regardless of activity. Rotation preserves the original absolute
// expiry and must never extend it.
const SessionAbsoluteLifetime = 12 * time.Hour

// BootstrapSecretLifetime is the decided lifetime of the installer-
// generated first-login secret (TP2 Decision 1, issue #1 comment
// 7402735757): 30 minutes wall-clock from generation, single use.
const BootstrapSecretLifetime = 30 * time.Minute

// SetupSessionLifetime is the decided lifetime of the first-login setup
// session (TP2 Decision 1): 15 minutes wall-clock from issuance. It
// covers the whole setup (password + TOTP enrollment + completion),
// not one step.
const SetupSessionLifetime = 15 * time.Minute

// MFAResetGrantLifetime is the decided lifetime of the MFA-reset grant
// issued on successful recovery (TP2 Decision 2, issue #1 comment
// 7402736526): 15 minutes. It covers the reset step only; the fresh
// enrollment has its own 10-minute pending window.
const MFAResetGrantLifetime = 15 * time.Minute

// ProductionAuthConfig is the mandatory configuration gate for any future
// login endpoint (TP3 checklist §6.5). Every field must be supplied by the
// operator through a reviewed configuration path; none of it may come from
// a request, a cookie, or a forwarded header. Validate fails closed when
// any gate is unmet, so a half-configured deployment cannot serve login.
type ProductionAuthConfig struct {
	// PublicOrigin is the single configured public origin, e.g.
	// "https://panel.example.com". Browser mutations must match it
	// exactly (see ValidateConfiguredOrigin).
	PublicOrigin string
	// TrustedProxies is the explicit allowlist of reverse proxies whose
	// X-Forwarded-For header may be trusted (IP or CIDR entries). Empty
	// means no proxy is trusted and forwarded headers are ignored.
	TrustedProxies []string
	// LimiterSecret is the 32-byte HMAC key for the durable login limiter.
	LimiterSecret []byte
	// TOTPKey is the 32-byte externally supplied key that encrypts TOTP
	// secrets at rest. It must live outside SQLite and outside backups.
	TOTPKey []byte
	// RecoveryPepper is the independent 32-byte pepper for recovery-code
	// digests. It must live outside the DB and backups; losing it means
	// reissuing codes, never recovering them from a backup.
	RecoveryPepper []byte
	// DevTokensAllowed must always be false for a production login
	// endpoint. Development bearer tokens are never a login mechanism.
	DevTokensAllowed bool
}

// Validate enforces every production configuration gate. It reports the
// first unmet gate; callers must refuse to serve login until it returns nil.
func (c ProductionAuthConfig) Validate() error {
	if _, err := ParseConfiguredOrigin(c.PublicOrigin); err != nil {
		return fmt.Errorf("public origin: %w", err)
	}
	if _, err := NewTrustedProxySet(c.TrustedProxies); err != nil {
		return fmt.Errorf("trusted proxies: %w", err)
	}
	if len(c.LimiterSecret) != 32 {
		return errors.New("limiter secret must be exactly 32 bytes")
	}
	if len(c.TOTPKey) != 32 {
		return errors.New("TOTP key must be exactly 32 bytes")
	}
	if len(c.RecoveryPepper) != 32 {
		return errors.New("recovery pepper must be exactly 32 bytes")
	}
	if c.DevTokensAllowed {
		return errors.New("development tokens must never be enabled for production login")
	}
	return nil
}

// ParseConfiguredOrigin validates a configured public origin and returns
// its canonical form ("https://host"). The origin must be HTTPS, carry no
// userinfo, path, query or fragment, and name a host. Anything else is a
// configuration error, never a runtime fallback.
func ParseConfiguredOrigin(raw string) (string, error) {
	if strings.TrimSpace(raw) != raw || raw == "" {
		return "", errors.New("origin must not be empty or padded")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("origin must be an https URL with a host and no path, query or fragment")
	}
	return "https://" + strings.ToLower(u.Host), nil
}
