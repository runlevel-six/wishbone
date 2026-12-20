package web

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"wishbone/internal/auth"
	"wishbone/internal/model"
)

const testClientID = "wishbone-test"

// fakeIdP is an in-process OpenID provider: discovery, JWKS and a token
// endpoint that checks PKCE and hands back an ID token signed with a test key.
// What the token says is decided per code by the test, through grant.
type fakeIdP struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	mu     sync.Mutex
	grants map[string]fakeGrant
	// discoveries counts discovery fetches, to show the result is cached.
	discoveries int
}

type fakeGrant struct {
	sub, nonce, aud, challenge string
	exp                        time.Time
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	f := &fakeIdP{t: t, key: key, grants: map[string]fakeGrant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.discoveries++
		f.mu.Unlock()
		writeJSON(w, map[string]any{
			"issuer":                                f.srv.URL,
			"authorization_endpoint":                f.srv.URL + "/authorize",
			"token_endpoint":                        f.srv.URL + "/token",
			"jwks_uri":                              f.srv.URL + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &f.key.PublicKey, KeyID: "test", Algorithm: "RS256", Use: "sig",
		}}})
	})
	mux.HandleFunc("/token", f.token)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	g, ok := f.grants[r.PostFormValue("code")]
	delete(f.grants, r.PostFormValue("code"))
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "invalid_grant"})
		return
	}
	// PKCE S256: the verifier must hash to the challenge sent at the start.
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]string{"error": "invalid_grant", "error_description": "pkce"})
		return
	}
	writeJSON(w, map[string]any{
		"access_token": "at-" + g.sub,
		"token_type":   "Bearer",
		"expires_in":   300,
		"id_token":     f.sign(g),
	})
}

func (f *fakeIdP) sign(g fakeGrant) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test"))
	if err != nil {
		f.t.Fatalf("signer: %v", err)
	}
	claims, _ := json.Marshal(map[string]any{
		"iss":                f.srv.URL,
		"sub":                g.sub,
		"aud":                g.aud,
		"exp":                g.exp.Unix(),
		"iat":                time.Now().Add(-time.Minute).Unix(),
		"nonce":              g.nonce,
		"preferred_username": "owner", // must never be used for matching
	})
	obj, err := signer.Sign(claims)
	if err != nil {
		f.t.Fatalf("sign: %v", err)
	}
	s, err := obj.CompactSerialize()
	if err != nil {
		f.t.Fatalf("serialize: %v", err)
	}
	return s
}

// oidcHarness is the usual harness with single sign-on configured against
// the given issuer.
func oidcHarness(t *testing.T, issuer string) *harness {
	h := newHarness(t)
	h.cfg.OIDCIssuer = issuer
	h.cfg.OIDCClientID = testClientID
	h.cfg.OIDCClientSecret = "test-secret"
	h.cfg.OIDCRedirectURL = "http://wishbone.test/auth/oidc/callback"
	h.cfg.OIDCName = "Authelia"
	h.srv = NewServer(h.cfg, h.st, h.srv.ex, h.srv.img, h.srv.log)
	return h
}

// started is a flow as it leaves for the provider.
type started struct {
	cookie                  *http.Cookie
	state, nonce, challenge string
}

// startFlow reads the redirect to the provider and the flow cookie set with it.
func startFlow(t *testing.T, rec *httptest.ResponseRecorder) started {
	t.Helper()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("start flow: status %d, want 303; body %s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("location: %v", err)
	}
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("no S256 PKCE challenge in %s", loc)
	}
	if q.Get("client_id") != testClientID || q.Get("response_type") != "code" {
		t.Fatalf("unexpected authorization request %s", loc)
	}
	if !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("scope %q lacks openid", q.Get("scope"))
	}
	c := cookieNamed(rec, oidcCookie)
	if c == nil || c.Value == "" {
		t.Fatal("no flow cookie")
	}
	if !c.HttpOnly || c.Path != "/auth/oidc" || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
		t.Errorf("flow cookie attributes: %+v", c)
	}
	return started{cookie: c, state: q.Get("state"), nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
}

// approve plays the provider's consent screen: it issues a code for sub, with
// the token claims the flow asked for unless mod changes them.
func (f *fakeIdP) approve(st started, sub string, mod func(*fakeGrant)) string {
	g := fakeGrant{sub: sub, nonce: st.nonce, aud: testClientID, challenge: st.challenge,
		exp: time.Now().Add(5 * time.Minute)}
	if mod != nil {
		mod(&g)
	}
	code := auth.NewToken()
	f.mu.Lock()
	f.grants[code] = g
	f.mu.Unlock()
	return code
}

// callback returns to Wishbone from the provider.
func callback(h *harness, session string, flowCookie *http.Cookie, query url.Values) *httptest.ResponseRecorder {
	req := newAuthedRequest(h, http.MethodGet, "/auth/oidc/callback?"+query.Encode(), session)
	if flowCookie != nil {
		req.AddCookie(flowCookie)
	}
	return serve(h, req)
}

func codeQuery(code, state string) url.Values {
	return url.Values{"code": {code}, "state": {state}}
}

// sessionFrom returns the session token a response set, or "".
func sessionFrom(rec *httptest.ResponseRecorder) string {
	if c := cookieNamed(rec, sessionCookie); c != nil {
		return c.Value
	}
	return ""
}

func mustLink(t *testing.T, h *harness, u *model.User, sub string) {
	t.Helper()
	if err := h.st.LinkIdentity(context.Background(), h.cfg.OIDCIssuer, sub, u.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
}

func isLinked(h *harness, u *model.User) bool {
	_, err := h.st.IdentityForUser(context.Background(), u.ID, h.cfg.OIDCIssuer)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		h.t.Fatalf("IdentityForUser: %v", err)
	}
	return err == nil
}

// (a) A linked identity signs in, and next is honored.
func TestOIDCLinkedIdentitySignsIn(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)
	mustLink(t, h, h.owner, "sub-owner")

	next := "/lists/" + h.list.ID
	fl := startFlow(t, h.get("/auth/oidc/login?next="+url.QueryEscape(next), ""))
	rec := callback(h, "", fl.cookie, codeQuery(idp.approve(fl, "sub-owner", nil), fl.state))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != next {
		t.Fatalf("callback: %d to %q, want 303 to %q; body %s",
			rec.Code, rec.Header().Get("Location"), next, rec.Body.String())
	}
	sess := sessionFrom(rec)
	if sess == "" {
		t.Fatal("no session cookie after a linked sign-in")
	}
	if c := cookieNamed(rec, oidcCookie); c == nil || c.MaxAge >= 0 {
		t.Error("the flow cookie was not cleared")
	}
	if got := h.get("/account", sess); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "owner") {
		t.Errorf("the new session does not work: %d", got.Code)
	}

	// Without next, home. And discovery happened once for both flows.
	fl = startFlow(t, h.get("/auth/oidc/login", ""))
	rec = callback(h, "", fl.cookie, codeQuery(idp.approve(fl, "sub-owner", nil), fl.state))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Errorf("callback without next: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if idp.discoveries != 1 {
		t.Errorf("discovery ran %d times, want once", idp.discoveries)
	}
}

// (b) An unlinked identity gets no session, whatever its other claims say.
func TestOIDCUnlinkedIdentityGetsNoSession(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)
	fl := startFlow(t, h.get("/auth/oidc/login", ""))
	rec := callback(h, "", fl.cookie, codeQuery(idp.approve(fl, "sub-nobody", nil), fl.state))
	if rec.Code >= 300 && rec.Code < 400 {
		t.Fatalf("unlinked identity redirected to %q", rec.Header().Get("Location"))
	}
	if sessionFrom(rec) != "" {
		t.Fatal("an unlinked identity got a session")
	}
	if !strings.Contains(rec.Body.String(), "linked to a Wishbone account yet") {
		t.Errorf("missing the not-linked message: %s", rec.Body.String())
	}
	if n, _ := h.st.CountUsers(context.Background()); n != 3 {
		t.Errorf("user count = %d, an account was created", n)
	}
}

// (c) A signed-in user links, and can then sign in with that identity.
func TestOIDCLinkThenSignIn(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)

	page := h.get("/account", h.ownerSession).Body.String()
	if !strings.Contains(page, `action="/account/identity/link"`) {
		t.Fatal("account page has no Link form")
	}
	fl := startFlow(t, h.post("/account/identity/link", h.ownerSession, nil))
	rec := callback(h, h.ownerSession, fl.cookie, codeQuery(idp.approve(fl, "sub-new", nil), fl.state))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" {
		t.Fatalf("link callback: %d to %q; body %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if !isLinked(h, h.owner) {
		t.Fatal("not linked after a successful callback")
	}
	if page := h.get("/account", h.ownerSession).Body.String(); !strings.Contains(page, `action="/account/identity/unlink"`) {
		t.Error("account page has no Unlink form once linked")
	}

	fl = startFlow(t, h.get("/auth/oidc/login", ""))
	rec = callback(h, "", fl.cookie, codeQuery(idp.approve(fl, "sub-new", nil), fl.state))
	if rec.Code != http.StatusSeeOther || sessionFrom(rec) == "" {
		t.Fatalf("sign-in with the new link: %d, no session", rec.Code)
	}
}

// (d) An identity already linked to someone else is refused.
func TestOIDCLinkRefusesAnIdentityLinkedElsewhere(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)
	mustLink(t, h, h.claimer, "sub-taken")

	fl := startFlow(t, h.post("/account/identity/link", h.ownerSession, nil))
	rec := callback(h, h.ownerSession, fl.cookie, codeQuery(idp.approve(fl, "sub-taken", nil), fl.state))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "already linked to another Wishbone account") {
		t.Errorf("missing the conflict message")
	}
	if isLinked(h, h.owner) {
		t.Error("owner was linked to someone else's identity")
	}
	u, err := h.st.UserByIdentity(context.Background(), h.cfg.OIDCIssuer, "sub-taken")
	if err != nil || u.ID != h.claimer.ID {
		t.Errorf("the existing link moved: %v", err)
	}
}

// (e) Every way a callback can be forged or stale is refused with no session.
func TestOIDCCallbackRejections(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)
	mustLink(t, h, h.owner, "sub-owner")

	cases := []struct {
		name string
		run  func(fl started) *httptest.ResponseRecorder
	}{
		{"state mismatch", func(fl started) *httptest.ResponseRecorder {
			return callback(h, "", fl.cookie, codeQuery(idp.approve(fl, "sub-owner", nil), "not-the-state"))
		}},
		{"missing cookie", func(fl started) *httptest.ResponseRecorder {
			return callback(h, "", nil, codeQuery(idp.approve(fl, "sub-owner", nil), fl.state))
		}},
		{"tampered cookie", func(fl started) *httptest.ResponseRecorder {
			payload, sig, _ := strings.Cut(fl.cookie.Value, ".")
			raw, _ := base64.RawURLEncoding.DecodeString(payload)
			var f oidcFlow
			_ = json.Unmarshal(raw, &f)
			f.Mode, f.UserID = oidcModeLink, h.stranger.ID
			b, _ := json.Marshal(f)
			bad := *fl.cookie
			bad.Value = base64.RawURLEncoding.EncodeToString(b) + "." + sig
			return callback(h, "", &bad, codeQuery(idp.approve(fl, "sub-owner", nil), fl.state))
		}},
		{"expired cookie", func(fl started) *httptest.ResponseRecorder {
			v, _ := h.srv.encodeFlow(&oidcFlow{State: fl.state, Nonce: fl.nonce, Mode: oidcModeLogin,
				Expires: time.Now().Add(-time.Minute).Unix()})
			old := &http.Cookie{Name: oidcCookie, Value: v}
			return callback(h, "", old, codeQuery(idp.approve(fl, "sub-owner", nil), fl.state))
		}},
		{"wrong nonce", func(fl started) *httptest.ResponseRecorder {
			code := idp.approve(fl, "sub-owner", func(g *fakeGrant) { g.nonce = "replayed" })
			return callback(h, "", fl.cookie, codeQuery(code, fl.state))
		}},
		{"wrong audience", func(fl started) *httptest.ResponseRecorder {
			code := idp.approve(fl, "sub-owner", func(g *fakeGrant) { g.aud = "some-other-app" })
			return callback(h, "", fl.cookie, codeQuery(code, fl.state))
		}},
		{"expired token", func(fl started) *httptest.ResponseRecorder {
			code := idp.approve(fl, "sub-owner", func(g *fakeGrant) { g.exp = time.Now().Add(-time.Hour) })
			return callback(h, "", fl.cookie, codeQuery(code, fl.state))
		}},
		{"provider error", func(fl started) *httptest.ResponseRecorder {
			return callback(h, "", fl.cookie, url.Values{"error": {"access_denied"}, "state": {fl.state}})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fl := startFlow(t, h.get("/auth/oidc/login", ""))
			rec := tc.run(fl)
			if rec.Code < 400 || (rec.Code >= 500 && rec.Code != http.StatusBadGateway) {
				t.Errorf("status %d, want a refusal", rec.Code)
			}
			if sessionFrom(rec) != "" {
				t.Error("a rejected callback created a session")
			}
			if c := cookieNamed(rec, oidcCookie); c == nil || c.MaxAge >= 0 {
				t.Error("the flow cookie was not cleared")
			}
			if !strings.Contains(rec.Body.String(), "Sign in") {
				t.Error("no friendly page")
			}
		})
	}
}

// (f) A link callback must come back to the session that started it.
func TestOIDCLinkCallbackNeedsTheSameSession(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)

	for _, tc := range []struct{ name, session string }{
		{"no session", ""},
		{"someone else's session", h.strangerSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fl := startFlow(t, h.post("/account/identity/link", h.ownerSession, nil))
			rec := callback(h, tc.session, fl.cookie, codeQuery(idp.approve(fl, "sub-x", nil), fl.state))
			if rec.Code != http.StatusForbidden {
				t.Errorf("status %d, want 403", rec.Code)
			}
			if sessionFrom(rec) != "" {
				t.Error("a session was created")
			}
			if isLinked(h, h.owner) || isLinked(h, h.stranger) {
				t.Error("an identity was linked")
			}
		})
	}
}

// (g) Linking takes nothing away: the password still works.
func TestOIDCPasswordStillWorksWhenLinked(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)
	mustLink(t, h, h.owner, "sub-owner")
	rec := h.postAnonymous("/login", "anon-csrf-key", url.Values{
		"username": {"owner"}, "password": {"correcthorsebattery"},
	})
	if rec.Code != http.StatusSeeOther || sessionFrom(rec) == "" {
		t.Fatalf("password sign-in for a linked user: %d", rec.Code)
	}
}

// (h) Unlinking removes the link, and that identity no longer signs in.
func TestOIDCUnlink(t *testing.T) {
	idp := newFakeIdP(t)
	h := oidcHarness(t, idp.srv.URL)
	mustLink(t, h, h.owner, "sub-owner")

	rec := h.post("/account/identity/unlink", h.ownerSession, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" {
		t.Fatalf("unlink: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if isLinked(h, h.owner) {
		t.Fatal("still linked")
	}
	fl := startFlow(t, h.get("/auth/oidc/login", ""))
	rec = callback(h, "", fl.cookie, codeQuery(idp.approve(fl, "sub-owner", nil), fl.state))
	if sessionFrom(rec) != "" {
		t.Error("an unlinked identity still signs in")
	}
}

// (i) An unreachable provider does not get in the way of passwords.
func TestOIDCProviderUnreachable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	issuer := dead.URL
	dead.Close()
	h := oidcHarness(t, issuer)

	if rec := h.get("/login", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Sign in with Authelia") {
		t.Fatalf("/login with the provider down: %d", rec.Code)
	}
	rec := h.postAnonymous("/login", "anon-csrf-key", url.Values{
		"username": {"owner"}, "password": {"correcthorsebattery"},
	})
	if rec.Code != http.StatusSeeOther || sessionFrom(rec) == "" {
		t.Fatalf("password sign-in with the provider down: %d", rec.Code)
	}
	rec = h.get("/auth/oidc/login", "")
	if rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "unavailable right now") {
		t.Errorf("SSO start with the provider down: %d %s", rec.Code, rec.Body.String())
	}
	if cookieNamed(rec, oidcCookie) != nil {
		t.Error("a flow cookie was set for a flow that never started")
	}
	rec = h.post("/account/identity/link", h.ownerSession, nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unavailable right now") {
		t.Errorf("link with the provider down: %d", rec.Code)
	}
}

const baseCSP = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'"

// With single sign-on off, nothing of it is visible and nothing changed.
func TestOIDCDisabledIsInvisible(t *testing.T) {
	h := newHarness(t)
	rec := h.get("/login?next=/claims", "")
	if got := rec.Header().Get("Content-Security-Policy"); got != baseCSP {
		t.Errorf("CSP = %q, want %q", got, baseCSP)
	}
	if strings.Contains(rec.Body.String(), "/auth/oidc") || strings.Contains(rec.Body.String(), "Sign in with") {
		t.Error("the login page mentions single sign-on")
	}
	if strings.Contains(h.get("/account", h.ownerSession).Body.String(), "/account/identity") {
		t.Error("the account page mentions single sign-on")
	}
	for _, tc := range []struct{ method, path, session string }{
		{http.MethodGet, "/auth/oidc/login", ""},
		{http.MethodGet, "/auth/oidc/callback?code=x&state=y", ""},
		{http.MethodGet, "/auth/oidc/callback?code=x&state=y", h.ownerSession},
		{http.MethodPost, "/account/identity/link", h.ownerSession},
		{http.MethodPost, "/account/identity/unlink", h.ownerSession},
	} {
		var form url.Values
		if tc.method == http.MethodPost {
			form = url.Values{}
		}
		if rec := h.request(tc.method, tc.path, tc.session, form); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
}

// With it on, form-action gains exactly the issuer's origin, and the login
// page offers the button with next carried through.
func TestOIDCEnabledCSPAndButton(t *testing.T) {
	h := oidcHarness(t, "https://auth.example.com:8443/realm")
	rec := h.get("/login?next=/claims", "")
	want := strings.Replace(baseCSP, "form-action 'self';",
		"form-action 'self' https://auth.example.com:8443;", 1)
	if got := rec.Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("CSP = %q, want %q", got, want)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Sign in with Authelia") ||
		!strings.Contains(body, `href="/auth/oidc/login?next=%2Fclaims"`) {
		t.Errorf("login page lacks the SSO button with next: %s", body)
	}
}
