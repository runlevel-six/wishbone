package web

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/oauth2"

	"wishbone/internal/model"
	"wishbone/internal/web/templates"
)

// renderAccount renders the account page with its single sign-on status.
func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, errMsg, okMsg string) {
	u := userFrom(r.Context())
	linked := false
	if s.oidc != nil {
		_, err := s.st.IdentityForUser(r.Context(), u.ID, s.cfg.OIDCIssuer)
		switch {
		case err == nil:
			linked = true
		case !errors.Is(err, model.ErrNotFound):
			s.fail(w, r, err)
			return
		}
	}
	s.render(w, r, status,
		templates.Account(s.page(w, r, "Account"), u.MustReset, errMsg, okMsg, linked))
}

// handleOIDCLogin starts a sign-in at the provider.
func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if !s.startOIDC(w, r, oidcModeLogin, "", next) {
		s.render(w, r, http.StatusServiceUnavailable,
			templates.Login(s.page(w, r, "Sign in"), "", msgSSOUnavailable, next))
	}
}

// handleIdentityLink starts a link at the provider, bound to the signed-in
// account. The callback will only link it to that same account.
func (s *Server) handleIdentityLink(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.startOIDC(w, r, oidcModeLink, u.ID, "") {
		s.renderAccount(w, r, http.StatusServiceUnavailable, msgSSOUnavailable, "")
	}
}

func (s *Server) handleIdentityUnlink(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if err := s.st.UnlinkIdentity(r.Context(), u.ID, s.cfg.OIDCIssuer); err != nil {
		s.fail(w, r, err)
		return
	}
	s.log.Info("sso identity unlinked", slog.String("user_id", u.ID))
	s.flash(w, templates.FlashOK, "Unlinked. You can still sign in with your password.")
	s.redirect(w, r, "/account")
}

// rejectOIDC logs why a callback was refused and shows a message on whichever
// page the person can act on: the account page when signed in, otherwise the
// sign-in page. It never creates a session.
func (s *Server) rejectOIDC(w http.ResponseWriter, r *http.Request, status int, reason, msg string, attrs ...any) {
	s.log.Warn("sso callback rejected", append([]any{slog.String("reason", reason)}, attrs...)...)
	if userFrom(r.Context()) != nil {
		s.renderAccount(w, r, status, msg, "")
		return
	}
	s.render(w, r, status, templates.Login(s.page(w, r, "Sign in"), "", msg, ""))
}

// handleOIDCCallback finishes both a sign-in and a link.
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	// One use only, whatever happens next.
	c, cookieErr := r.Cookie(oidcCookie)
	s.setFlowCookie(w, "", -1)

	if cookieErr != nil || c.Value == "" {
		s.rejectOIDC(w, r, http.StatusBadRequest, "missing flow cookie", msgSSOFailed)
		return
	}
	flow, err := s.decodeFlow(c.Value, time.Now())
	if err != nil {
		s.rejectOIDC(w, r, http.StatusBadRequest, err.Error(), msgSSOFailed)
		return
	}
	if !nonceMatches(q.Get("state"), flow.State) {
		s.rejectOIDC(w, r, http.StatusBadRequest, "state mismatch", msgSSOFailed)
		return
	}
	if e := q.Get("error"); e != "" {
		// The provider's own error code is safe to log; it is not a secret.
		s.rejectOIDC(w, r, http.StatusBadRequest, "provider error", msgSSOFailed,
			slog.String("error", e))
		return
	}

	oc, verifier, err := s.oidc.provider(ctx)
	if err != nil {
		s.rejectOIDC(w, r, http.StatusServiceUnavailable, err.Error(), msgSSOUnavailable)
		return
	}
	tok, err := oc.Exchange(s.oidc.ctx(ctx), q.Get("code"), oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		s.rejectOIDC(w, r, http.StatusBadGateway, "token exchange failed", msgSSOFailed)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		s.rejectOIDC(w, r, http.StatusBadGateway, "no id_token in token response", msgSSOFailed)
		return
	}
	idt, err := verifier.Verify(s.oidc.ctx(ctx), raw)
	if err != nil {
		s.rejectOIDC(w, r, http.StatusUnauthorized, "id token verification failed", msgSSOFailed,
			slog.Any("err", err))
		return
	}
	if !nonceMatches(idt.Nonce, flow.Nonce) {
		s.rejectOIDC(w, r, http.StatusUnauthorized, "nonce mismatch", msgSSOFailed)
		return
	}
	if idt.Subject == "" {
		s.rejectOIDC(w, r, http.StatusUnauthorized, "id token without subject", msgSSOFailed)
		return
	}

	// The configured issuer, which the verifier has just checked the token
	// against, and the subject: nothing else identifies the person.
	switch flow.Mode {
	case oidcModeLogin:
		s.finishOIDCLogin(w, r, idt.Subject, flow.Next)
	case oidcModeLink:
		s.finishOIDCLink(w, r, idt.Subject, flow.UserID)
	default:
		s.rejectOIDC(w, r, http.StatusBadRequest, "unknown flow mode", msgSSOFailed)
	}
}

func (s *Server) finishOIDCLogin(w http.ResponseWriter, r *http.Request, subject, next string) {
	user, err := s.st.UserByIdentity(r.Context(), s.cfg.OIDCIssuer, subject)
	if errors.Is(err, model.ErrNotFound) {
		s.log.Info("sso sign-in for an unlinked identity")
		s.render(w, r, http.StatusUnauthorized,
			templates.Login(s.page(w, r, "Sign in"), "", msgSSONotLinked, next))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.startSession(w, r, user); err != nil {
		s.fail(w, r, err)
		return
	}
	s.log.Info("sso sign-in", slog.String("user_id", user.ID))
	// The same rules as a password sign-in.
	if user.MustReset {
		s.flash(w, templates.FlashWarn, "Welcome back. Please choose a new password.")
		s.redirect(w, r, "/account")
		return
	}
	if next = safeNext(next); next != "" {
		s.redirect(w, r, next)
		return
	}
	s.redirect(w, r, "/")
}

func (s *Server) finishOIDCLink(w http.ResponseWriter, r *http.Request, subject, flowUserID string) {
	u := userFrom(r.Context())
	if u == nil || flowUserID == "" || u.ID != flowUserID {
		attrs := []any{slog.String("flow_user_id", flowUserID)}
		if u != nil {
			attrs = append(attrs, slog.String("user_id", u.ID))
		}
		s.rejectOIDC(w, r, http.StatusForbidden, "link without a matching session",
			"Sign in with your password, then link from your account page.", attrs...)
		return
	}
	err := s.st.LinkIdentity(r.Context(), s.cfg.OIDCIssuer, subject, u.ID)
	if errors.Is(err, model.ErrConflict) {
		s.log.Warn("sso link refused: identity already linked", slog.String("user_id", u.ID))
		s.renderAccount(w, r, http.StatusConflict, msgSSOLinkedElsewhere, "")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.log.Info("sso identity linked", slog.String("user_id", u.ID))
	s.flash(w, templates.FlashOK, "Linked.")
	s.redirect(w, r, "/account")
}
