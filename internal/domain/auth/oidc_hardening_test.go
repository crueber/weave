package auth

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/config"
)

func TestEmailVerifiedForms(t *testing.T) {
	for v, want := range map[any]bool{false: true, "false": true, "FALSE": true, " false ": true, true: false, "true": false, nil: false, "": false, float64(0): false} {
		if got := emailUnverified(v); got != want {
			t.Errorf("emailUnverified(%#v) = %v, want %v", v, got, want)
		}
	}
	c, idp := newClient(t)
	cl := userClaims("s@x.io", "weave-users")
	cl["email_verified"] = "false"
	if w := c.signIn(idp, cl); !strings.HasPrefix(w.Header().Get("Location"), "/login?error=") {
		t.Fatalf(`email_verified "false" must be rejected: %d %s`, w.Code, w.Header().Get("Location"))
	}
	// an absent claim is still tolerated (not every IdP sends it)
	cl = userClaims("absent@x.io", "weave-users")
	delete(cl, "email_verified")
	if w := c.signIn(idp, cl); w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("absent email_verified must be tolerated: %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestUserinfoMergedOnlyForSameSubject(t *testing.T) {
	c, idp := newClient(t)
	// ID token has no email/groups: they would come from userinfo
	idp.mu.Lock()
	idp.userinfo = map[string]any{"sub": "someone-else", "email": "victim@x.io", "groups": []string{"weave-admins"}}
	idp.mu.Unlock()
	w := c.signIn(idp, map[string]any{"sub": "s1", "name": "N"})
	if !strings.HasPrefix(w.Header().Get("Location"), "/login?error=") {
		t.Fatalf("userinfo for another subject must be ignored: %d %s", w.Code, w.Header().Get("Location"))
	}
	idp.mu.Lock()
	idp.userinfo = map[string]any{"sub": "s1", "email": "ok@x.io", "groups": []string{"weave-admins"}}
	idp.mu.Unlock()
	w = c.signIn(idp, map[string]any{"sub": "s1", "name": "N"})
	if w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("userinfo for the same subject must be merged: %d %s", w.Code, w.Header().Get("Location"))
	}
}

func TestCookiesSecureFromBaseURLNotForwardedHeader(t *testing.T) {
	c, idp := newClient(t)
	// http base URL: a spoofed X-Forwarded-Proto must not flip Secure
	w := c.do("GET", "/auth/oidc/login?next=/boards/x", nil, map[string]string{"X-Forwarded-Proto": "https"})
	if w.Code != 303 {
		t.Fatalf("start: %d", w.Code)
	}
	for _, ck := range w.Result().Cookies() {
		if ck.Secure {
			t.Errorf("cookie %s Secure under http BaseURL", ck.Name)
		}
	}
	// https base URL: every cookie is Secure + HttpOnly + Lax, including the state, PKCE and next cookies
	cfg := cfgOf(c.e)
	https := config.Config{DataDir: cfg.DataDir, BaseURL: "https://weave.test", SecretKey: cfg.SecretKey, SessionHours: cfg.SessionHours}
	c.e.Svc["config"] = https
	w = c.do("GET", "/auth/oidc/login?next=/boards/x", nil, nil)
	names := map[string]bool{}
	for _, ck := range w.Result().Cookies() {
		names[ck.Name] = true
		if !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
			t.Errorf("cookie %s: Secure=%v HttpOnly=%v SameSite=%v", ck.Name, ck.Secure, ck.HttpOnly, ck.SameSite)
		}
	}
	for _, n := range []string{oidcStateCk, oidcVerifierCk, oidcNextCk} {
		if !names[n] {
			t.Errorf("missing cookie %s", n)
		}
	}
	_ = idp
}

func TestLogoutOnlyOnPost(t *testing.T) {
	c, idp := newClient(t)
	c.signIn(idp, userClaims("root@x.io", "weave-admins"))
	if w := c.do("GET", "/logout", nil, nil); w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("GET /logout: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("GET", "/settings", nil, nil); w.Code != 200 {
		t.Fatalf("GET /logout must not end the session: %d", w.Code)
	}
	if w := c.do("POST", "/logout", nil, nil); w.Code != 303 {
		t.Fatalf("POST /logout: %d", w.Code)
	}
	if w := c.do("GET", "/settings", nil, nil); w.Code != 303 {
		t.Fatal("POST /logout must end the session")
	}
}

func TestOIDCStateSingleUse(t *testing.T) {
	c, idp := newClient(t)
	idp.mu.Lock()
	idp.claims = userClaims("once@x.io", "weave-users")
	idp.mu.Unlock()

	w := c.do("GET", "/auth/oidc/login", nil, nil)
	if w.Code != 303 {
		t.Fatalf("oidc start: %d", w.Code)
	}
	loc, _ := url.Parse(w.Header().Get("Location"))
	q := loc.Query()
	state := q.Get("state")
	idp.mu.Lock()
	idp.nonce = q.Get("nonce")
	idp.challenge = q.Get("code_challenge")
	idp.mu.Unlock()

	// Save the state + PKCE cookies before the first callback clears them.
	savedCookies := append([]*http.Cookie(nil), c.cookies...)
	cbPath := "/auth/oidc/callback?code=abc&state=" + url.QueryEscape(state)

	// First use succeeds and clears the state/PKCE cookies.
	w1 := c.do("GET", cbPath, nil, nil)
	if w1.Code != 303 || w1.Header().Get("Location") != "/" {
		t.Fatalf("first callback: %d %s", w1.Code, w1.Header().Get("Location"))
	}
	cleared := map[string]bool{}
	for _, ck := range w1.Result().Cookies() {
		if ck.MaxAge < 0 {
			cleared[ck.Name] = true
		}
	}
	if !cleared[oidcStateCk] || !cleared[oidcVerifierCk] {
		t.Fatalf("callback must clear state and PKCE cookies: %+v", cleared)
	}

	// Replaying the same state with the saved cookies must be rejected and must not create a session.
	c.cookies = savedCookies
	w2 := c.do("GET", cbPath, nil, nil)
	if w2.Code != 303 || !strings.HasPrefix(w2.Header().Get("Location"), "/login?error=") {
		t.Fatalf("replayed callback must be rejected: %d %s", w2.Code, w2.Header().Get("Location"))
	}
	for _, ck := range w2.Result().Cookies() {
		if ck.Name == CookieName && ck.Value != "" {
			t.Fatal("replayed callback must not issue a session cookie")
		}
	}

	// Direct API callback must also reject replayed states.
	apiOut := call[OIDCAuthorizeOut](t, c.e, "auth.oidc.authorize", NoInput{})
	loc2, _ := url.Parse(apiOut.URL)
	idp.mu.Lock()
	idp.nonce = loc2.Query().Get("nonce")
	idp.challenge = loc2.Query().Get("code_challenge")
	idp.mu.Unlock()
	if _, err := callLogin(c, apiOut.State, apiOut.Verifier); err != nil {
		t.Fatalf("first API callback: %v", err)
	}
	if _, err := callLogin(c, apiOut.State, apiOut.Verifier); err == nil {
		t.Fatal("replayed API callback state must be rejected")
	}
}

func callLogin(c *client, state, verifier string) (LoginOut, error) {
	return callOIDCCallback(c, OIDCCallbackIn{Code: "abc", State: state, Verifier: verifier})
}

func callOIDCCallback(c *client, in OIDCCallbackIn) (LoginOut, error) {
	w := c.do("GET", "/api/v1/auth/oidc/callback?code="+url.QueryEscape(in.Code)+"&state="+url.QueryEscape(in.State)+"&code_verifier="+url.QueryEscape(in.Verifier), nil, nil)
	if w.Code != 200 {
		return LoginOut{}, &httpError{code: w.Code, body: w.Body.String()}
	}
	return LoginOut{Token: "ok"}, nil
}

type httpError struct {
	code int
	body string
}

func (e *httpError) Error() string { return e.body }
