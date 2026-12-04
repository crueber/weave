package localidp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

func TestUserFromOS(t *testing.T) {
	cases := []struct {
		name     string
		gecos    string
		username string
		wantName string
		wantMail string
	}{
		{
			name:     "linux gecos commas",
			gecos:    "Alice Example,Room 101,555-1234",
			username: "alice",
			wantName: "Alice Example",
			wantMail: "alice@local.weave",
		},
		{
			name:     "windows domain prefix and empty display name",
			gecos:    "",
			username: `CORP\Bob.Smith`,
			wantName: "Bob.Smith",
			wantMail: "bob.smith@local.weave",
		},
		{
			name:     "special chars stripped from slug",
			gecos:    "   , , ",
			username: `DEV\J@ne+Doe!_1`,
			wantName: `J@ne+Doe!_1`,
			wantMail: "jnedoe_1@local.weave",
		},
		{
			name:     "all empty falls back safely",
			gecos:    "",
			username: "",
			wantName: "Local User",
			wantMail: "local@local.weave",
		},
		{
			name:     "non-ascii username falls back to local",
			gecos:    "Pat",
			username: "???",
			wantName: "Pat",
			wantMail: "local@local.weave",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := userFromOS(tc.gecos, tc.username)
			if got.Sub != "local-owner" {
				t.Fatalf("Sub = %q, want local-owner", got.Sub)
			}
			if got.Name != tc.wantName {
				t.Fatalf("Name = %q, want %q", got.Name, tc.wantName)
			}
			if got.Email != tc.wantMail {
				t.Fatalf("Email = %q, want %q", got.Email, tc.wantMail)
			}
			if !slices.Equal(got.Groups, []string{"weave-admins", "weave-users"}) {
				t.Fatalf("Groups = %v", got.Groups)
			}
		})
	}

	cur := CurrentOSUser()
	if cur.Sub != "local-owner" || cur.Name == "" || !strings.HasSuffix(cur.Email, "@local.weave") {
		t.Fatalf("CurrentOSUser() invalid: %+v", cur)
	}
}

func startTestIDP(t *testing.T, u User) (*Server, *httptest.Server, string) {
	t.Helper()
	var srv *httptest.Server
	var idp *Server
	redirectURI := "http://127.0.0.1:41234/auth/oidc/callback"
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	var err error
	idp, err = New(Config{
		BaseURL:      srv.URL,
		ClientID:     "weave-desktop",
		ClientSecret: "secret-123",
		RedirectURI:  redirectURI,
		User:         u,
	})
	if err != nil {
		t.Fatal(err)
	}
	return idp, srv, redirectURI
}

func TestOIDCFlowWithGoOIDC(t *testing.T) {
	_, srv, redirectURI := startTestIDP(t, User{
		Name:   "Local Tester",
		Email:  "tester@local.weave",
		Groups: []string{"weave-admins", "weave-users"},
	})
	idpAddr := strings.TrimPrefix(srv.URL, "http://")
	hc := HTTPClient(idpAddr)
	ctx := oidc.ClientContext(context.Background(), hc)
	ctx = context.WithValue(ctx, oauth2.HTTPClient, hc)

	prov, err := oidc.NewProvider(ctx, LogicalIssuer)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if prov.Endpoint().AuthURL != srv.URL+"/authorize" || prov.Endpoint().TokenURL != srv.URL+"/token" {
		t.Fatalf("unexpected endpoints: %+v", prov.Endpoint())
	}

	// Verify JWKS alias /.well-known/jwks.json also works.
	resp, err := hc.Get(srv.URL + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("jwks alias status = %d", resp.StatusCode)
	}

	oc := &oauth2.Config{
		ClientID:     "weave-desktop",
		ClientSecret: "secret-123",
		Endpoint:     prov.Endpoint(),
		RedirectURL:  redirectURI,
		Scopes:       []string{"openid", "profile", "email", "groups"},
	}
	verifier := oauth2.GenerateVerifier()
	state := "state-xyz"
	nonce := "nonce-abc"
	authURL := oc.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))

	noRedirect := &http.Client{
		Transport: hc.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authResp, err := noRedirect.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	authResp.Body.Close()
	if authResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize status = %d, want 302", authResp.StatusCode)
	}
	loc, err := url.Parse(authResp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != state {
		t.Fatalf("unexpected redirect location %q", authResp.Header.Get("Location"))
	}

	tok, err := oc.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		t.Fatal("missing id_token")
	}

	idt, err := prov.Verifier(&oidc.Config{ClientID: "weave-desktop"}).Verify(ctx, rawID)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if idt.Issuer != LogicalIssuer || idt.Subject != "local-owner" || idt.Nonce != nonce {
		t.Fatalf("unexpected id_token fields: iss=%q sub=%q nonce=%q", idt.Issuer, idt.Subject, idt.Nonce)
	}
	var claims struct {
		Email         string   `json:"email"`
		EmailVerified bool     `json:"email_verified"`
		Name          string   `json:"name"`
		Groups        []string `json:"groups"`
	}
	if err := idt.Claims(&claims); err != nil {
		t.Fatal(err)
	}
	if claims.Email != "tester@local.weave" || !claims.EmailVerified || claims.Name != "Local Tester" ||
		!slices.Equal(claims.Groups, []string{"weave-admins", "weave-users"}) {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	ui, err := prov.UserInfo(ctx, oauth2.StaticTokenSource(tok))
	if err != nil {
		t.Fatalf("UserInfo: %v", err)
	}
	if ui.Subject != "local-owner" || ui.Email != "tester@local.weave" {
		t.Fatalf("unexpected userinfo: %+v", ui)
	}

	// Single-use code: reusing the same code must fail.
	if _, err := oc.Exchange(ctx, code, oauth2.VerifierOption(verifier)); err == nil {
		t.Fatal("expected code replay to fail")
	}
}

func TestPKCEAndAuthFailures(t *testing.T) {
	_, srv, redirectURI := startTestIDP(t, User{Name: "Test", Email: "test@local.weave"})
	idpAddr := strings.TrimPrefix(srv.URL, "http://")
	hc := HTTPClient(idpAddr)

	noRedirect := &http.Client{
		Transport: hc.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	v1 := oauth2.GenerateVerifier()
	challenge := oauth2.S256ChallengeFromVerifier(v1)
	authURL := srv.URL + "/authorize?" + url.Values{
		"client_id":             {"weave-desktop"},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"code_challenge_method": {"S256"},
		"code_challenge":        {challenge},
		"state":                 {"s1"},
		"scope":                 {"openid"},
	}.Encode()

	resp, err := noRedirect.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	code := loc.Query().Get("code")

	// Wrong code_verifier (using client_secret_post).
	tokResp, err := hc.PostForm(srv.URL+"/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {"weave-desktop"},
		"client_secret": {"secret-123"},
		"redirect_uri":  {redirectURI},
		"code":          {code},
		"code_verifier": {"wrong-verifier-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on wrong PKCE verifier, got %d", tokResp.StatusCode)
	}
	var errBody map[string]string
	_ = json.NewDecoder(tokResp.Body).Decode(&errBody)
	if errBody["error"] != "invalid_grant" {
		t.Fatalf("unexpected error body: %+v", errBody)
	}

	// Non-loopback host must be refused by HTTPClient.
	if _, err := hc.Get("https://example.com/.well-known/openid-configuration"); err == nil {
		t.Fatal("expected HTTPClient to refuse non-loopback host")
	}
}
