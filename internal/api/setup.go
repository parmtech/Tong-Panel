package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/parmtech/tong-panel/internal/auth"
)

// setupFirstLogin is the first-login entry point (D1, TP2 Decision 1).
// It is setup-only, not a login route: presenting the installer-
// generated bootstrap secret issues a 15-minute setup-scoped session
// and nothing else. The session cannot touch any panel function. The
// route is registered only when Server.Setup is configured; a server
// without it answers 404, exactly as for the (nonexistent) login
// routes. Dev bearer tokens are never accepted here — the wrapper
// never consults s.Keys — and a dev-token-only caller gets the same
// generic denial as anyone else.
//
// The secret is the credential for this step, so there is no session
// or CSRF token to check yet; the exact-Origin check (configured
// origin, TLS-only, exactly one Origin header) is the CSRF defense
// for this call. Every failure — wrong, expired, reused or superseded
// secret, an already-bootstrapped panel, limiter denial, or an
// infrastructure failure — maps to one generic 401 (TP3 2.8).
func (s *Server) setupFirstLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if s.Setup == nil || !s.Setup.ValidateOrigin(r) {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Secret string `json:"secret"`
	}
	if err := decodeSetupBody(r, &body); err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	session, err := s.Setup.PresentSecret(r.Context(), body.Secret, peerIP)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	cookie, err := auth.SecureSessionCookie(session.Token, session.Expires)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{
		"csrf_token": session.CSRF,
		"expires_at": session.Expires.Format(time.RFC3339Nano),
	})
}

// setupMFAReset is the MFA-reset entry point (D3/D-H, TP2 Decisions
// 2/12/13). It is setup-only, not a login route: presenting the reset
// grant issued by a successful recovery issues a 15-minute
// setup-scoped session bound to the existing activated owner, and
// nothing else. The session authorises exactly the two acts (re-prove
// the password, enroll fresh TOTP); completion revokes the old
// enrollment and activates the fresh one. No ordinary session is ever
// issued by the grant or by the reset (Decision 2's no-session rule,
// scoped to ordinary/login sessions). Every failure maps to the same
// generic 401 as the secret presentation.
func (s *Server) setupMFAReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if s.Setup == nil || !s.Setup.ValidateOrigin(r) {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Grant string `json:"grant"`
	}
	if err := decodeSetupBody(r, &body); err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	session, err := s.Setup.PresentGrant(r.Context(), body.Grant, peerIP)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	cookie, err := auth.SecureSessionCookie(session.Token, session.Expires)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{
		"csrf_token": session.CSRF,
		"expires_at": session.Expires.Format(time.RFC3339Nano),
	})
}

// setupTotalLoss is the total-loss entry point (TP2 round 22, Comment
// C, Q5). It is setup-only, not a login route: presenting the
// total-loss secret issued by the half-A ceremony (tongctl reset-mfa)
// issues a 15-minute setup-scoped session bound to the existing
// activated owner, and nothing else. The session authorises exactly
// the two acts (re-prove the password, enroll fresh TOTP); completion
// revokes the old enrollment and activates the fresh one. A
// first-login secret presented here is denied (wrong purpose), as a
// total-loss secret presented to /setup/first-login is. No ordinary
// session is ever issued by the secret or by the reset. Every failure
// maps to the same generic 401 as the other presentations.
func (s *Server) setupTotalLoss(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if s.Setup == nil || !s.Setup.ValidateOrigin(r) {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Secret string `json:"secret"`
	}
	if err := decodeSetupBody(r, &body); err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	session, err := s.Setup.PresentTotalLossSecret(r.Context(), body.Secret, peerIP)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	cookie, err := auth.SecureSessionCookie(session.Token, session.Expires)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{
		"csrf_token": session.CSRF,
		"expires_at": session.Expires.Format(time.RFC3339Nano),
	})
}

// setupHandler is a setup-scoped handler: it receives the validated
// setup session token and its public state. The wrapper has already
// enforced TLS, the exact Origin, the setup cookie and CSRF.
type setupHandler func(w http.ResponseWriter, r *http.Request, token string, state auth.SetupState)

// setupProtected fences the setup acts. It mirrors protected() but
// accepts ONLY a setup session: no dev bearer token, no ordinary
// session (setup sessions live in a separate table, so an ordinary
// token cannot resolve here, and a setup token cannot resolve in the
// ordinary check path). Mutations require the exact configured Origin
// and the setup session's CSRF token, exactly as other mutations do.
func (s *Server) setupProtected(h setupHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Setup == nil {
			fail(w, http.StatusNotFound, "not_found")
			return
		}
		if r.TLS == nil {
			fail(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		cookie, err := r.Cookie(auth.BrowserCookieName)
		if err != nil || cookie.Value == "" {
			fail(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		count := 0
		for _, c := range r.Cookies() {
			if c.Name == auth.BrowserCookieName {
				count++
			}
		}
		if count != 1 {
			fail(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		state, ok, err := s.Setup.CheckSetup(r.Context(), cookie.Value)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
				return
			}
			fail(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !ok {
			fail(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !sameTLSOrigin(r) || !s.Setup.ValidateOrigin(r) {
				fail(w, http.StatusForbidden, "csrf_failed")
				return
			}
			csrfOK, err := s.Setup.CheckSetupCSRF(r.Context(), cookie.Value, r.Header.Get("X-CSRF-Token"))
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
					return
				}
				fail(w, http.StatusForbidden, "csrf_failed")
				return
			}
			if !csrfOK {
				fail(w, http.StatusForbidden, "csrf_failed")
				return
			}
		}
		h(w, r, cookie.Value, state)
	}
}

// setupPassword is the first setup act: set the owner username, tenant
// name and strong password (bootstrap mode — the owner is created or
// activated at completion), or re-prove the existing password (reset
// mode — the bound identity's verifier is verified, never changed).
// Any service failure is one generic 400 (TP3 2.8).
func (s *Server) setupPassword(w http.ResponseWriter, r *http.Request, token string, _ auth.SetupState) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	var body struct {
		Username   string `json:"username"`
		TenantName string `json:"tenant_name"`
		Password   string `json:"password"`
	}
	if err := decodeSetupBody(r, &body); err != nil {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	if err := s.Setup.SetPassword(r.Context(), token, body.Username, body.TenantName, []byte(body.Password), peerIP); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setupMFABegin is the second setup act, first half: generate the TOTP
// secret and return its otpauth URI and base32 form once, over TLS.
func (s *Server) setupMFABegin(w http.ResponseWriter, r *http.Request, token string, _ auth.SetupState) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	uri, secret, err := s.Setup.BeginTOTP(r.Context(), token, peerIP)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"otpauth_uri":  uri,
		"totp_secret":  secret,
		"instructions": "Add this secret to your authenticator app, then confirm with the current code. The secret is shown once.",
	})
}

// setupMFAConfirm is the second setup act, second half: verify the
// current TOTP code against the pending enrollment. A wrong or expired
// code is the same generic 400 as any other step failure.
func (s *Server) setupMFAConfirm(w http.ResponseWriter, r *http.Request, token string, _ auth.SetupState) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeSetupBody(r, &body); err != nil {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	ok, err := s.Setup.ConfirmTOTP(r.Context(), token, body.Code, peerIP)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	if !ok {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// setupComplete is the terminal setup act: activate the owner (create,
// activate, or reset, per the session's mode), issue the first
// recovery codes, and revoke the setup session. The codes are returned
// once and the setup cookie is cleared; after this call the operator
// logs in normally. Completion without a confirmed enrollment is
// denied with no state change (round-12 F2 / round-16 F5).
func (s *Server) setupComplete(w http.ResponseWriter, r *http.Request, token string, _ auth.SetupState) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	peerIP, err := s.Setup.ClientIP(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	codes, err := s.Setup.CompleteSetup(r.Context(), token, peerIP)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		fail(w, http.StatusBadRequest, "setup_failed")
		return
	}
	http.SetCookie(w, auth.ExpiredSessionCookie())
	writeJSON(w, http.StatusOK, map[string]any{
		"recovery_codes": codes,
		"instructions":   "Store these recovery codes somewhere safe. Each code works once, and they are shown only here.",
	})
}

// decodeSetupBody reads a bounded, strictly-shaped JSON body. Unknown
// fields, trailing data and oversized bodies are all denied the same
// way as a malformed body: the handler maps the failure generically.
func decodeSetupBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("missing body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
