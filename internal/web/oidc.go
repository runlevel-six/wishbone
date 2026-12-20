package web

// Single sign-on through OpenID Connect.
//
// The rule this file exists to keep: a provider identity only ever signs in to
// an account somebody already linked it to, while signed in with their
// password. Matching is on the ID token's subject at the configured issuer,
// never on a username or an email address, and an unlinked identity never
// creates an account or a session. Invites remain the only way in.
//
// The OIDC HTTP traffic deliberately does not go through internal/fetch: that
// client refuses private addresses because it fetches URLs users typed, while
// the identity provider is the operator's own and is often on the LAN.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"wishbone/internal/auth"
	"wishbone/internal/config"
)

const (
	oidcCookie     = "wishbone_oidc"
	oidcCookiePath = "/auth/oidc"
	oidcFlowTTL    = 10 * time.Minute

	oidcModeLogin = "login"
	oidcModeLink  = "link"

	// oidcCookieLabel separates the flow cookie's MAC from every other use of
	// the secret key, CSRF tokens in particular.
	oidcCookieLabel = "wishbone oidc flow cookie v1"

	msgSSOUnavailable = "Single sign-on is unavailable right now. Sign in with your password."
	msgSSONotLinked   = "That sign-in isn't linked to a Wishbone account yet. " +
		"Sign in with your password, then link it from your account page."
	msgSSOLinkedElsewhere = "That sign-in is already linked to another Wishbone account."
	msgSSOFailed          = "That sign-in did not work. Please try again."
)

// oidcClient holds the provider, discovered lazily on first use so an
// unreachable provider never stops the app from starting or password sign-in
// from working.
type oidcClient struct {
	cfg  *config.Config
	http *http.Client

	mu       sync.Mutex
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func newOIDCClient(cfg *config.Config) *oidcClient {
	return &oidcClient{
		cfg:  cfg,
		http: &http.Client{Timeout: 10 * time.Second},
	}
}

// ctx attaches the dedicated HTTP client, which go-oidc and oauth2 both use for
// discovery, the JWKS and the token exchange.
func (o *oidcClient) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, o.http)
}

// provider returns the discovered configuration, discovering it if this is the
// first call or the previous attempts failed. Only success is cached.
func (o *oidcClient) provider(ctx context.Context) (*oauth2.Config, *oidc.IDTokenVerifier, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.oauth != nil {
		return o.oauth, o.verifier, nil
	}
	p, err := oidc.NewProvider(o.ctx(ctx), o.cfg.OIDCIssuer)
	if err != nil {
		return nil, nil, fmt.Errorf("oidc discovery: %w", err)
	}
	o.oauth = &oauth2.Config{
		ClientID:     o.cfg.OIDCClientID,
		ClientSecret: o.cfg.OIDCClientSecret,
		RedirectURL:  o.cfg.OIDCRedirectURL,
		Endpoint:     p.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "profile"},
	}
	// Checks the signature, issuer, audience and expiry.
	o.verifier = p.Verifier(&oidc.Config{ClientID: o.cfg.OIDCClientID})
	return o.oauth, o.verifier, nil
}

// oidcFlow is what the flow cookie carries between leaving for the provider
// and coming back.
type oidcFlow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Mode     string `json:"m"`
	UserID   string `json:"u,omitempty"`
	Next     string `json:"x,omitempty"`
	Expires  int64  `json:"e"`
}

func (s *Server) oidcMAC(payload string) []byte {
	k := hmac.New(sha256.New, s.cfg.SecretKey)
	k.Write([]byte(oidcCookieLabel))
	mac := hmac.New(sha256.New, k.Sum(nil))
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func (s *Server) encodeFlow(f *oidcFlow) (string, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.oidcMAC(payload)), nil
}

func (s *Server) decodeFlow(v string, now time.Time) (*oidcFlow, error) {
	payload, sig, ok := strings.Cut(v, ".")
	if !ok {
		return nil, errors.New("malformed flow cookie")
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.oidcMAC(payload)) {
		return nil, errors.New("flow cookie failed authentication")
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errors.New("malformed flow cookie")
	}
	var f oidcFlow
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, errors.New("malformed flow cookie")
	}
	if now.Unix() > f.Expires {
		return nil, errors.New("flow cookie expired")
	}
	return &f, nil
}

func (s *Server) setFlowCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcCookie,
		Value:    value,
		Path:     oidcCookiePath,
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

// startOIDC generates the flow secrets, stores them in the flow cookie and
// sends the browser to the provider. It reports false when the provider could
// not be reached; nothing has been written to w in that case.
func (s *Server) startOIDC(w http.ResponseWriter, r *http.Request, mode, userID, next string) bool {
	oc, _, err := s.oidc.provider(r.Context())
	if err != nil {
		s.log.Warn("sso unavailable", "err", err)
		return false
	}
	f := &oidcFlow{
		State:    auth.NewToken(),
		Nonce:    auth.NewToken(),
		Verifier: oauth2.GenerateVerifier(),
		Mode:     mode,
		UserID:   userID,
		Next:     next,
		Expires:  time.Now().Add(oidcFlowTTL).Unix(),
	}
	v, err := s.encodeFlow(f)
	if err != nil {
		s.log.Error("encode oidc flow", "err", err)
		return false
	}
	s.setFlowCookie(w, v, int(oidcFlowTTL.Seconds()))
	to := oc.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier))
	http.Redirect(w, r, to, http.StatusSeeOther)
	return true
}

// cspFormAction is the CSP form-action source list. With single sign-on on, the
// issuer's origin is added: browsers apply form-action to the redirect that
// follows the account page's Link form.
func cspFormAction(cfg *config.Config) string {
	if !cfg.OIDCEnabled() {
		return "'self'"
	}
	u, err := url.Parse(cfg.OIDCIssuer)
	if err != nil || u.Host == "" {
		return "'self'"
	}
	return "'self' " + u.Scheme + "://" + u.Host
}

// nonceMatches compares in constant time.
func nonceMatches(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
