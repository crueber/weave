package server_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Without mcp:admin an admin's token is an ordinary member: ops that decide by role inside the handler (a global
// webhook) refuse it; with mcp:admin the same admin keeps system administration.
func TestOAuthAdminWithoutAdminScopeIsMember(t *testing.T) {
	o := newOAuthT(t)
	acookie := o.adminSession("admin-session")
	verifier, challenge := pkce()
	client := o.register(oauthRedirect)
	hook := map[string]any{"op": "webhook.create", "args": map[string]any{"name": "g", "url": "https://hooks.example.com/g"}}

	code, _ := o.grant(acookie, o.params(client, challenge, "mcp:read mcp:write mcp:admin"), nil)
	_, tok := o.exchange(client, code, verifier)
	cs := o.mcpSession(tok["access_token"].(string), "toolsets=all")
	if m, isErr, _ := callTool(t, cs, "weave_call", hook); !isErr {
		t.Fatalf("an admin's read+write token created a global webhook: %v", m)
	}
	var n int
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM webhooks`).Scan(&n)
	if n != 0 {
		t.Fatalf("webhook rows: %d", n)
	}

	code, _ = o.grant(acookie, o.params(client, challenge, "mcp:read mcp:write mcp:admin"), url.Values{"admin": {"1"}})
	_, tok = o.exchange(client, code, verifier)
	cs = o.mcpSession(tok["access_token"].(string), "toolsets=all")
	if m, isErr, _ := callTool(t, cs, "weave_call", hook); isErr {
		t.Fatalf("an admin's mcp:admin token must create a global webhook: %v", m)
	}
}

// Redirect hosts reach a CSP header and the consent screen: only ASCII names and IP literals are accepted, so a
// homograph is impossible (a punycode name is ASCII and shown as such).
func TestOAuthRedirectHostRules(t *testing.T) {
	o := newOAuthT(t)
	post := func(uri string) int {
		b, _ := json.Marshal(map[string]any{"redirect_uris": []string{uri}})
		res, err := http.Post(o.ts.URL+"/oauth/register", "application/json", strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	cyr := "аpple.com" // Cyrillic a
	for _, bad := range []string{"https://a.com;sandbox/cb", "https://a.com,b.com/cb", "https://a_b.com/cb", "https://" + cyr + "/cb", "https://" + cyr + ":8443/cb"} {
		if st := post(bad); st != 400 {
			t.Errorf("%q: %d, want 400", bad, st)
		}
	}
	for _, good := range []string{"https://xn--pple-43d.com/cb", "https://app.example.com:8443/cb", "https://[2001:db8::1]/cb"} {
		if st := post(good); st != 201 {
			t.Errorf("%q: %d, want 201", good, st)
		}
	}
}

// Only never-used clients count against the cap, and a full cap evicts the oldest of them instead of refusing.
func TestOAuthRegisterEvictsUnused(t *testing.T) {
	t.Setenv("WEAVE_OAUTH_MAX_CLIENTS", "3")
	o := newOAuthT(t)
	cookie := o.session("fay@example.com", "fay-session")
	used := o.register(oauthRedirect)
	_, challenge := pkce()
	o.grant(cookie, o.params(used, challenge, ""), url.Values{"access": {"read"}})
	var ids []string
	for i := 0; i < 6; i++ {
		ids = append(ids, o.register("https://example.com/cb"))
	}
	var n int
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM oauth_clients WHERE last_used_at IS NULL`).Scan(&n)
	if n != 3 {
		t.Fatalf("unused clients: %d, want 3 (the cap)", n)
	}
	var has int
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM oauth_clients WHERE id=?`, used).Scan(&has)
	if has != 1 {
		t.Fatal("a client with a grant was evicted")
	}
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM oauth_clients WHERE id=?`, ids[0]).Scan(&has)
	if has != 0 {
		t.Fatal("the oldest unused client should have been evicted")
	}
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM oauth_clients WHERE id=?`, ids[5]).Scan(&has)
	if has != 1 {
		t.Fatal("the newest registration must survive")
	}
}

func TestOAuthRegisterOwnBucket(t *testing.T) {
	t.Setenv("WEAVE_RATE_LIMIT_OAUTH", "0")
	t.Setenv("WEAVE_RATE_LIMIT_OAUTH_REGISTER", "6") // burst 5
	e := newEnv(t)
	var codes []int
	for i := 0; i < 8; i++ {
		res, err := http.Post(e.ts.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://example.com/cb"]}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		codes = append(codes, res.StatusCode)
	}
	if codes[4] != 201 || codes[7] != 429 {
		t.Fatalf("register bucket (burst 5): %v", codes)
	}
}

// A refresh reports the scopes the token really carries: a demoted admin's mcp:admin is dropped.
func TestOAuthRefreshReportsEffectiveScope(t *testing.T) {
	o := newOAuthT(t)
	acookie := o.adminSession("admin-session")
	verifier, challenge := pkce()
	client := o.register(oauthRedirect)
	code, _ := o.grant(acookie, o.params(client, challenge, "mcp:read mcp:write mcp:admin"), url.Values{"admin": {"1"}})
	_, tok := o.exchange(client, code, verifier)
	if tok["scope"] != "mcp:read mcp:write mcp:admin" {
		t.Fatalf("setup scope: %v", tok["scope"])
	}
	if _, err := o.d.Exec(`UPDATE users SET role='boardUser' WHERE email='root@x.io'`); err != nil {
		t.Fatal(err)
	}
	st, out := o.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {client}})
	if st != 200 || out["scope"] != "mcp:read mcp:write" {
		t.Fatalf("refresh after demotion: %d %v", st, out["scope"])
	}
}
