package server_test

// The OAuth 2.1 authorization server for /mcp, driven the way a native client drives it: register, authorize
// with a browser session (consent), PKCE token exchange, call /mcp with the token, refresh, revoke.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/crueber/weave/internal/domain/auth"
)

const oauthRedirect = "http://127.0.0.1:53682/callback"

type oauthT struct {
	*env
	hc *http.Client
}

func newOAuthT(t *testing.T) *oauthT {
	e := newEnv(t)
	t.Setenv("WEAVE_RATE_LIMIT_OAUTH", "0")
	t.Setenv("WEAVE_RATE_LIMIT_OAUTH_REGISTER", "0")
	return &oauthT{e, &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (o *oauthT) form(method, path string, v url.Values, hdr map[string]string) (int, http.Header, string) {
	var body io.Reader
	if v != nil {
		body = strings.NewReader(v.Encode())
	}
	req, _ := http.NewRequest(method, o.ts.URL+path, body)
	if v != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, x := range hdr {
		req.Header.Set(k, x)
	}
	res, err := o.hc.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(b)
}

func (o *oauthT) register(uris ...string) string {
	o.t.Helper()
	b, _ := json.Marshal(map[string]any{"client_name": "Test App", "redirect_uris": uris, "token_endpoint_auth_method": "none"})
	res, err := http.Post(o.ts.URL+"/oauth/register", "application/json", strings.NewReader(string(b)))
	if err != nil {
		o.t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(res.Body).Decode(&m)
	if res.StatusCode != 201 {
		o.t.Fatalf("register: %d %v", res.StatusCode, m)
	}
	return m["client_id"].(string)
}

func (o *oauthT) session(email, tok string) string {
	o.t.Helper()
	if _, err := auth.MintKey(context.Background(), o.d, email, "boardUser"); err != nil {
		o.t.Fatal(err)
	}
	if _, err := o.d.Exec(`INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at) VALUES(?,(SELECT id FROM users WHERE email=?),?,?,?)`, "s-"+tok, email, sha(tok), "2026-01-01T00:00:00Z", "2099-01-01T00:00:00Z"); err != nil {
		o.t.Fatal(err)
	}
	return "weave_session=" + tok
}

func pkce() (verifier, challenge string) {
	verifier = strings.Repeat("v", 10) + "abcdefghijklmnopqrstuvwxyz0123456789-._~ABCDEF"
	h := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(h[:])
}

func (o *oauthT) params(client, challenge, scope string) url.Values {
	v := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {oauthRedirect}, "state": {"st8"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {"http://weave.test/mcp"}}
	if scope != "" {
		v.Set("scope", scope)
	}
	return v
}

var hiddenRe = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

// consent loads the consent page for cookie and returns its hidden fields.
func (o *oauthT) consent(cookie string, p url.Values) (int, url.Values, string) {
	code, _, body := o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie})
	f := url.Values{}
	for _, m := range hiddenRe.FindAllStringSubmatch(body, -1) {
		f.Set(m[1], strings.NewReplacer("&#34;", `"`, "&amp;", "&", "&#43;", "+").Replace(m[2]))
	}
	return code, f, body
}

// grant runs consent and returns the authorization code (or the Location when none).
func (o *oauthT) grant(cookie string, p url.Values, extra url.Values) (code, loc string) {
	o.t.Helper()
	st, f, body := o.consent(cookie, p)
	if st != 200 || f.Get("csrf") == "" {
		o.t.Fatalf("consent page: %d %s", st, body)
	}
	for k, v := range extra {
		f[k] = v
	}
	if f.Get("decision") == "" {
		f.Set("decision", "allow")
	}
	st, h, _ := o.form("POST", "/oauth/authorize", f, map[string]string{"Cookie": cookie})
	if st != 303 {
		o.t.Fatalf("consent post: %d", st)
	}
	loc = h.Get("Location")
	u, _ := url.Parse(loc)
	return u.Query().Get("code"), loc
}

func (o *oauthT) token(v url.Values) (int, map[string]any) {
	o.t.Helper()
	st, _, body := o.form("POST", "/oauth/token", v, nil)
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	return st, m
}

func (o *oauthT) exchange(client, code, verifier string) (int, map[string]any) {
	return o.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "redirect_uri": {oauthRedirect}, "code_verifier": {verifier}})
}

func (o *oauthT) mcpStatus(tok string) int {
	req, _ := http.NewRequest("POST", o.ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := o.hc.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestOAuthFullFlow(t *testing.T) {
	o := newOAuthT(t)
	cookie := o.session("alice@example.com", "alice-session")
	client := o.register(oauthRedirect)
	verifier, challenge := pkce()

	// discovery names Weave as the authorization server
	res, _ := http.Get(o.ts.URL + "/.well-known/oauth-protected-resource/mcp")
	var prm map[string]any
	_ = json.NewDecoder(res.Body).Decode(&prm)
	res.Body.Close()
	if as, _ := prm["authorization_servers"].([]any); len(as) != 1 || as[0] != "http://weave.test" {
		t.Fatalf("protected resource: %v", prm)
	}
	res, _ = http.Get(o.ts.URL + "/.well-known/oauth-authorization-server")
	var md map[string]any
	_ = json.NewDecoder(res.Body).Decode(&md)
	res.Body.Close()
	if md["token_endpoint"] != "http://weave.test/oauth/token" || md["code_challenge_methods_supported"].([]any)[0] != "S256" || res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("metadata: %v", md)
	}

	// unauthenticated browsers go through the login first and come back
	st, h, _ := o.form("GET", "/oauth/authorize?"+o.params(client, challenge, "").Encode(), nil, nil)
	if st != 303 || !strings.HasPrefix(h.Get("Location"), "/login?next=%2Foauth%2Fauthorize") {
		t.Fatalf("anonymous authorize: %d %q", st, h.Get("Location"))
	}

	// consent page: names the client and the redirect host; its CSP lets the form return to the app only
	st, f, body := o.consent(cookie, o.params(client, challenge, ""))
	if st != 200 || !strings.Contains(body, "Test App") || !strings.Contains(body, "127.0.0.1:53682") || !strings.Contains(body, "Read only") {
		t.Fatalf("consent: %d", st)
	}
	_ = f
	code, loc := o.grant(cookie, o.params(client, challenge, ""), nil)
	if !strings.HasPrefix(loc, oauthRedirect+"?") || !strings.Contains(loc, "state=st8") || !strings.Contains(loc, "iss=") || !strings.HasPrefix(code, "wco_") {
		t.Fatalf("redirect: %s", loc)
	}

	// wrong verifier burns the code
	if st, m := o.exchange(client, code, "x"+verifier[1:]); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %v", st, m)
	}
	if st, m := o.exchange(client, code, verifier); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("code reuse after failure: %d %v", st, m)
	}

	// the good path
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	// redirect-uri mismatch at the token endpoint
	bad := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client}, "redirect_uri": {"http://127.0.0.1:53682/other"}, "code_verifier": {verifier}}
	if st, m := o.token(bad); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("redirect mismatch: %d %v", st, m)
	}
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	st, tok := o.exchange(client, code, verifier)
	if st != 200 || tok["token_type"] != "Bearer" || tok["scope"] != "mcp:read mcp:write" || tok["expires_in"].(float64) != 3600 {
		t.Fatalf("token: %d %v", st, tok)
	}
	access, refresh := tok["access_token"].(string), tok["refresh_token"].(string)
	// replaying the redeemed code revokes the grant it produced
	if st, m := o.exchange(client, code, verifier); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("code replay: %d %v", st, m)
	}
	if o.mcpStatus(access) != 401 {
		t.Fatalf("a replayed code must revoke the tokens it produced")
	}

	// fresh grant: use it for real
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok = o.exchange(client, code, verifier)
	access, refresh = tok["access_token"].(string), tok["refresh_token"].(string)
	cs := o.mcpSession(access, "")
	if m, isErr, _ := callTool(t, cs, "weave_auth_whoami", nil); isErr || m["item"].(map[string]any)["user"].(map[string]any)["email"] != "alice@example.com" {
		t.Fatalf("whoami over OAuth: %v", m)
	}
	// stored hashed only
	var n int
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM oauth_tokens WHERE token_hash IN (?,?)`, access, refresh).Scan(&n)
	if n != 0 {
		t.Fatal("tokens must not be stored in clear")
	}

	// refresh rotates; the old refresh token's reuse revokes the whole family
	st, t2 := o.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	if st != 200 || t2["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", st, t2)
	}
	if o.mcpStatus(t2["access_token"].(string)) != 200 {
		t.Fatal("refreshed access token must work")
	}
	if st, m := o.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}}); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("refresh reuse: %d %v", st, m)
	}
	if o.mcpStatus(t2["access_token"].(string)) != 401 {
		t.Fatal("reuse detection must revoke the access token of the family")
	}
	if st, _ := o.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t2["refresh_token"].(string)}, "client_id": {client}}); st != 400 {
		t.Fatal("the rotated refresh token of a revoked family must be dead")
	}

	// revocation (RFC 7009) and the Settings revoke
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok = o.exchange(client, code, verifier)
	if st, _, _ := o.form("POST", "/oauth/revoke", url.Values{"token": {tok["refresh_token"].(string)}, "client_id": {client}}, nil); st != 200 {
		t.Fatalf("revoke: %d", st)
	}
	if o.mcpStatus(tok["access_token"].(string)) != 401 {
		t.Fatal("revoked grant must stop working")
	}
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok = o.exchange(client, code, verifier)
	var gid string
	_ = o.d.QueryRow(`SELECT id FROM oauth_grants WHERE revoked_at IS NULL`).Scan(&gid)
	if st, _, body := o.form("POST", "/ui/settings/mcpapps/revoke?grantId="+gid, nil, map[string]string{"Cookie": cookie, "HX-Request": "true"}); st != 200 || strings.Contains(body, gid) {
		t.Fatalf("settings revoke: %d %s", st, body)
	}
	if o.mcpStatus(tok["access_token"].(string)) != 401 {
		t.Fatal("grant revoked in Settings must stop working")
	}
	// the Connected apps section lists a live grant and never a token
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok = o.exchange(client, code, verifier)
	_, _, page := o.form("GET", "/settings?section=mcpapps", nil, map[string]string{"Cookie": cookie})
	if !strings.Contains(page, "Test App") || strings.Contains(page, tok["access_token"].(string)) {
		t.Fatalf("connected apps section: %.300s", page)
	}

	// a deactivated user's token stops at once
	if _, err := o.d.Exec(`UPDATE users SET is_deactivated=1 WHERE email='alice@example.com'`); err != nil {
		t.Fatal(err)
	}
	if o.mcpStatus(tok["access_token"].(string)) != 401 {
		t.Fatal("deactivated user's token must stop working")
	}
}

func TestOAuthTokenRules(t *testing.T) {
	o := newOAuthT(t)
	cookie := o.session("bob@example.com", "bob-session")
	client := o.register(oauthRedirect)
	verifier, challenge := pkce()
	code, _ := o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok := o.exchange(client, code, verifier)
	access := tok["access_token"].(string)

	// expired access token
	if _, err := o.d.Exec(`UPDATE oauth_tokens SET expires_at='2020-01-01T00:00:00Z' WHERE kind='access'`); err != nil {
		t.Fatal(err)
	}
	if o.mcpStatus(access) != 401 {
		t.Fatal("expired access token must be refused")
	}
	// wrong audience
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok = o.exchange(client, code, verifier)
	access = tok["access_token"].(string)
	if o.mcpStatus(access) != 200 {
		t.Fatal("setup")
	}
	if _, err := o.d.Exec(`UPDATE oauth_grants SET resource='http://other.example/mcp'`); err != nil {
		t.Fatal(err)
	}
	if o.mcpStatus(access) != 401 {
		t.Fatal("a token bound to another resource must be refused at /mcp")
	}
	// wrong resource on request
	p := o.params(client, challenge, "")
	p.Set("resource", "http://other.example/mcp")
	st, _, _ := o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie})
	if st != 303 {
		t.Fatalf("wrong resource: %d", st)
	}
	_, h, _ := o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie})
	if !strings.Contains(h.Get("Location"), "error=invalid_target") {
		t.Fatalf("wrong resource must be invalid_target: %s", h.Get("Location"))
	}
	// plain PKCE and missing PKCE are refused
	p = o.params(client, challenge, "")
	p.Set("code_challenge_method", "plain")
	_, h, _ = o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie})
	if !strings.Contains(h.Get("Location"), "error=invalid_request") {
		t.Fatalf("plain PKCE: %s", h.Get("Location"))
	}
	// redirect URI mismatch is never redirected to
	p = o.params(client, challenge, "")
	p.Set("redirect_uri", "https://evil.example.com/cb")
	st, h, _ = o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie})
	if st != 400 || h.Get("Location") != "" {
		t.Fatalf("redirect mismatch: %d %q", st, h.Get("Location"))
	}
	// loopback: any port; a different path is not allowed
	p = o.params(client, challenge, "")
	p.Set("redirect_uri", "http://127.0.0.1:60000/callback")
	if st, _, _ := o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie}); st != 200 {
		t.Fatalf("loopback port flex: %d", st)
	}
	p.Set("redirect_uri", "http://127.0.0.1:60000/elsewhere")
	if st, _, _ := o.form("GET", "/oauth/authorize?"+p.Encode(), nil, map[string]string{"Cookie": cookie}); st != 400 {
		t.Fatalf("loopback other path: %d", st)
	}
	// a client from a different registration cannot redeem this client's code
	other := o.register(oauthRedirect)
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	if st, m := o.exchange(other, code, verifier); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("code of another client: %d %v", st, m)
	}
	// unknown scope
	_, h, _ = o.form("GET", "/oauth/authorize?"+o.params(client, challenge, "bogus").Encode(), nil, map[string]string{"Cookie": cookie})
	if !strings.Contains(h.Get("Location"), "error=invalid_scope") {
		t.Fatalf("unknown scope: %s", h.Get("Location"))
	}
	// expired code
	code, _ = o.grant(cookie, o.params(client, challenge, ""), nil)
	if _, err := o.d.Exec(`UPDATE oauth_codes SET expires_at='2020-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if st, m := o.exchange(client, code, verifier); st != 400 || m["error"] != "invalid_grant" {
		t.Fatalf("expired code: %d %v", st, m)
	}
	// denying redirects with access_denied
	_, loc := o.grant(cookie, o.params(client, challenge, ""), url.Values{"decision": {"deny"}})
	if !strings.Contains(loc, "error=access_denied") {
		t.Fatalf("deny: %s", loc)
	}
	// a forged/foreign CSRF value is refused
	_, f, _ := o.consent(cookie, o.params(client, challenge, ""))
	f.Set("csrf", "1.deadbeef")
	f.Set("decision", "allow")
	if st, _, _ := o.form("POST", "/oauth/authorize", f, map[string]string{"Cookie": cookie}); st != 403 {
		t.Fatalf("bad csrf: %d", st)
	}
	// the consent CSP keeps script/frame/connect lockdown and omits form-action so multi-hop client callbacks
	// (e.g. www.cursor.com -> cursor.com -> app scheme) are not blocked after the POST; error pages keep form-action 'self'
	_, hh, _ := o.form("GET", "/oauth/authorize?"+o.params(client, challenge, "").Encode(), nil, map[string]string{"Cookie": cookie})
	if csp := hh.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "form-action") || strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("consent CSP: %s", csp)
	}
	_, errHdr, _ := o.form("GET", "/oauth/authorize?client_id=nope", nil, map[string]string{"Cookie": cookie})
	if csp := errHdr.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") {
		t.Fatalf("error consent CSP missing form-action 'self': %s", csp)
	}
	_, fPost, _ := o.consent(cookie, o.params(client, challenge, ""))
	fPost.Set("decision", "allow")
	stPost, hPost, _ := o.form("POST", "/oauth/authorize", fPost, map[string]string{"Cookie": cookie})
	if stPost != 303 || strings.Contains(hPost.Get("Content-Security-Policy"), "form-action") {
		t.Fatalf("consent POST redirect st=%d csp=%s", stPost, hPost.Get("Content-Security-Policy"))
	}
	// public-client Basic Auth (client_id with empty password) is accepted on POST /oauth/token
	locURL, _ := url.Parse(hPost.Get("Location"))
	basicAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(client+":"))
	stTok, _, bodyTok := o.form("POST", "/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {locURL.Query().Get("code")},
		"redirect_uri": {oauthRedirect}, "code_verifier": {verifier},
	}, map[string]string{"Authorization": basicAuth})
	if stTok != 200 || !strings.Contains(bodyTok, `"access_token":"wat_`) {
		t.Fatalf("basic auth public token exchange failed: %d %s", stTok, bodyTok)
	}
	// the token endpoint ignores the query string and refuses GET
	if st, _, _ := o.form("GET", "/oauth/token", nil, nil); st == 200 {
		t.Fatal("GET /oauth/token must not work")
	}
}

func TestOAuthScopes(t *testing.T) {
	o := newOAuthT(t)
	bd := o.newBoard("Scoped")
	cookie := o.session("carol@example.com", "carol-session")
	verifier, challenge := pkce()
	client := o.register(oauthRedirect)

	// read-only choice: write tools are neither listed nor callable
	code, _ := o.grant(cookie, o.params(client, challenge, ""), url.Values{"access": {"read"}})
	_, tok := o.exchange(client, code, verifier)
	if tok["scope"] != "mcp:read" {
		t.Fatalf("scope: %v", tok["scope"])
	}
	cs := o.mcpSession(tok["access_token"].(string), "toolsets=all")
	names := toolNames(t, cs)
	if names["weave_card_create"] || !names["weave_card_get"] {
		t.Fatalf("read-only grant lists writes: create=%v get=%v", names["weave_card_create"], names["weave_card_get"])
	}
	if m, isErr, _ := callTool(t, cs, "weave_call", map[string]any{"op": "card.create", "args": map[string]any{"listId": bd.a, "name": "x"}}); !isErr || (errCodeOf(m) != "forbidden" && errCodeOf(m) != "not_found") {
		t.Fatalf("write through weave_call with a read-only grant: %v", m)
	}

	// default grant: read+write; credentials ops are never reachable by OAuth; admin scope is not granted to non-admins
	code, _ = o.grant(cookie, o.params(client, challenge, "mcp:read mcp:write mcp:admin"), url.Values{"admin": {"1"}})
	_, tok = o.exchange(client, code, verifier)
	if tok["scope"] != "mcp:read mcp:write" {
		t.Fatalf("a non-admin must not receive mcp:admin: %v", tok["scope"])
	}
	cs = o.mcpSession(tok["access_token"].(string), "toolsets=all")
	names = toolNames(t, cs)
	if !names["weave_card_get"] || names["weave_apikey_generate"] || names["weave_oauth_grant_revoke"] {
		t.Fatalf("credential ops must be hidden from OAuth: %v", names["weave_apikey_generate"])
	}
	if m, isErr, _ := callTool(t, cs, "weave_call", map[string]any{"op": "apikey.generate", "args": map[string]any{"id": "me"}}); !isErr {
		t.Fatalf("apikey.generate over OAuth: %v", m)
	}

	// an admin can grant mcp:admin, and only when ticked
	acookie := o.adminSession("admin-session")
	code, _ = o.grant(acookie, o.params(client, challenge, "mcp:read mcp:write mcp:admin"), nil)
	_, tok = o.exchange(client, code, verifier)
	if tok["scope"] != "mcp:read mcp:write" {
		t.Fatalf("admin scope is off unless ticked: %v", tok["scope"])
	}
	code, _ = o.grant(acookie, o.params(client, challenge, "mcp:read mcp:write mcp:admin"), url.Values{"admin": {"1"}})
	_, tok = o.exchange(client, code, verifier)
	if tok["scope"] != "mcp:read mcp:write mcp:admin" {
		t.Fatalf("admin scope when ticked: %v", tok["scope"])
	}
}

func TestOAuthAgentsAndPathsUnchanged(t *testing.T) {
	o := newOAuthT(t)
	client := o.register(oauthRedirect)
	_, challenge := pkce()
	// an agent account (even with a session row planted for it) is not a human: it cannot authorize
	bd := o.newBoard("Agents")
	agent := o.must(o.admin, "POST", "/agents", map[string]any{"name": "Bot", "boardIds": []string{bd.id}, "role": "worker"})
	var agentID string
	if err := o.d.QueryRow(`SELECT id FROM users WHERE is_agent=1`).Scan(&agentID); err != nil || agent["key"] == nil {
		t.Fatalf("agent not created: %v %v", err, agent)
	}
	if _, err := o.d.Exec(`INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at) VALUES('sag',?,?,?,?)`, agentID, sha("agent-cookie"), "2026-01-01T00:00:00Z", "2099-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	st, h, _ := o.form("GET", "/oauth/authorize?"+o.params(client, challenge, "").Encode(), nil, map[string]string{"Cookie": "weave_session=agent-cookie"})
	if st != 303 || !strings.HasPrefix(h.Get("Location"), "/login") {
		t.Fatalf("agent authorize: %d %q", st, h.Get("Location"))
	}
	// an API key in a header cannot authorize either
	st, h, _ = o.form("GET", "/oauth/authorize?"+o.params(client, challenge, "").Encode(), nil, map[string]string{"Authorization": "Bearer " + o.admin})
	if st != 303 || !strings.HasPrefix(h.Get("Location"), "/login") {
		t.Fatalf("api key authorize: %d %q", st, h.Get("Location"))
	}
	// API keys still work at /mcp, cookies still do not
	if o.mcpStatus(o.admin) != 200 {
		t.Fatal("API key path changed")
	}
	req, _ := http.NewRequest("POST", o.ts.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Cookie", "weave_session=agent-cookie")
	res, _ := o.hc.Do(req)
	res.Body.Close()
	if res.StatusCode != 401 {
		t.Fatalf("cookie at /mcp: %d", res.StatusCode)
	}
}

func TestOAuthRegistration(t *testing.T) {
	o := newOAuthT(t)
	post := func(body string) int {
		res, err := http.Post(o.ts.URL+"/oauth/register", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for name, body := range map[string]string{
		"http non-loopback": `{"redirect_uris":["http://example.com/cb"]}`,
		"fragment":          `{"redirect_uris":["https://example.com/cb#x"]}`,
		"custom scheme":     `{"redirect_uris":["myapp://cb"]}`,
		"none":              `{"redirect_uris":[]}`,
		"secret client":     `{"redirect_uris":["https://example.com/cb"],"token_endpoint_auth_method":"client_secret_basic"}`,
		"implicit":          `{"redirect_uris":["https://example.com/cb"],"grant_types":["implicit"]}`,
		"userinfo":          `{"redirect_uris":["https://u:p@example.com/cb"]}`,
	} {
		if st := post(body); st != 400 {
			t.Errorf("%s: %d, want 400", name, st)
		}
	}
	if st := post(`{"redirect_uris":["https://example.com/cb"],"client_name":"` + strings.Repeat("x", 100000) + `"}`); st != 400 {
		t.Errorf("oversized body: %d", st)
	}
	if st := post(`{"redirect_uris":["https://example.com/cb","http://localhost:1234/cb"]}`); st != 201 {
		t.Errorf("valid: %d", st)
	}
	// unused registrations expire
	if _, err := o.d.Exec(`UPDATE oauth_clients SET created_at='2020-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	o.register("https://example.com/cb2") // prune runs on register
	var n int
	_ = o.d.QueryRow(`SELECT COUNT(*) FROM oauth_clients`).Scan(&n)
	if n != 1 {
		t.Errorf("unused registrations must expire: %d left", n)
	}
	// CORS preflight on the machine endpoints; none on authorize
	req, _ := http.NewRequest("OPTIONS", o.ts.URL+"/oauth/token", nil)
	req.Header.Set("Origin", "https://inspector.example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	res, _ := o.hc.Do(req)
	res.Body.Close()
	if res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("token preflight: %v", res.Header)
	}
	res, _ = http.Get(o.ts.URL + "/oauth/authorize")
	res.Body.Close()
	if res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("authorize must never be CORS-open")
	}
}

func (o *oauthT) adminSession(tok string) string {
	o.t.Helper()
	if _, err := o.d.Exec(`INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at) VALUES(?,(SELECT id FROM users WHERE email='root@x.io'),?,?,?)`, "s-"+tok, sha(tok), "2026-01-01T00:00:00Z", "2099-01-01T00:00:00Z"); err != nil {
		o.t.Fatal(err)
	}
	return "weave_session=" + tok
}

func toolNames(t *testing.T, cs *sdk.ClientSession) map[string]bool {
	t.Helper()
	tl, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]bool{}
	for _, x := range tl.Tools {
		m[x.Name] = true
	}
	return m
}

// The login round trip: an anonymous authorize goes to /login?next=<the request>, and a signed-in visitor of that
// login URL lands back on exactly the authorize request, query intact.
func TestOAuthLoginRoundTrip(t *testing.T) {
	o := newOAuthT(t)
	cookie := o.session("dave@example.com", "dave-session")
	client := o.register(oauthRedirect)
	_, challenge := pkce()
	p := o.params(client, challenge, "mcp:read mcp:write")
	authURL := "/oauth/authorize?" + p.Encode()
	_, h, _ := o.form("GET", authURL, nil, nil)
	login := h.Get("Location")
	if !strings.HasPrefix(login, "/login?next=") {
		t.Fatalf("login redirect: %q", login)
	}
	_, h, _ = o.form("GET", login, nil, map[string]string{"Cookie": cookie}) // as if just signed in
	if h.Get("Location") != authURL {
		t.Fatalf("back from login:\n got %q\nwant %q", h.Get("Location"), authURL)
	}
	// and the non-200 pages are real HTML
	st, hh, _ := o.form("GET", "/oauth/authorize?client_id=nope", nil, map[string]string{"Cookie": cookie})
	if st != 400 || !strings.HasPrefix(hh.Get("Content-Type"), "text/html") {
		t.Fatalf("error page: %d %q", st, hh.Get("Content-Type"))
	}
	st, hh, _ = o.form("GET", "/oauth/authorize?client_id=nope", nil, nil)
	if st != 400 || !strings.HasPrefix(hh.Get("Content-Type"), "text/html") {
		t.Fatalf("anonymous error page: %d %q", st, hh.Get("Content-Type"))
	}
}

// Cross-site browsers: the consent POST is refused (cookie or not); the cookie-less machine endpoints pass.
// The registration endpoint is rate-limited per client address.
func TestOAuthCrossSiteAndRateLimit(t *testing.T) {
	o := newOAuthT(t)
	cookie := o.session("erin@example.com", "erin-session")
	client := o.register(oauthRedirect)
	_, challenge := pkce()
	_, f, _ := o.consent(cookie, o.params(client, challenge, ""))
	f.Set("decision", "allow")
	cross := map[string]string{"Cookie": cookie, "Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example.com"}
	if st, _, _ := o.form("POST", "/oauth/authorize", f, cross); st != 403 {
		t.Fatalf("cross-site consent POST: %d, want 403", st)
	}
	if st, _, _ := o.form("POST", "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"wrt_x"}, "client_id": {client}}, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://inspector.example.com"}); st != 400 {
		t.Fatalf("cross-site token POST must reach the endpoint (invalid_grant): %d", st)
	}
	if st, _, _ := o.form("POST", "/oauth/revoke", url.Values{"token": {"wrt_x"}, "client_id": {client}}, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://inspector.example.com"}); st != 200 {
		t.Fatalf("cross-site revoke POST: %d", st)
	}
	req, _ := http.NewRequest("POST", o.ts.URL+"/oauth/register", strings.NewReader(`{"redirect_uris":["https://example.com/cb"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://inspector.example.com")
	res, err := o.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("cross-site register: %d", res.StatusCode)
	}
}

func TestOAuthRegisterRateLimited(t *testing.T) {
	t.Setenv("WEAVE_RATE_LIMIT_OAUTH", "6") // burst 30, 6/min
	e := newEnv(t)
	got429 := false
	for i := 0; i < 45 && !got429; i++ {
		res, err := http.Post(e.ts.URL+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["https://example.com/cb"]}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		got429 = res.StatusCode == 429
	}
	if !got429 {
		t.Fatal("registration must be rate limited")
	}
	// the REST ops oauth.grant.* are not in the OAuth bucket
	for i := 0; i < 40; i++ {
		if code, _ := e.api(e.admin, "GET", "/oauth/grants", nil); code != 200 {
			t.Fatalf("oauth.grant.list throttled as an OAuth endpoint: %d", code)
		}
	}
}

// weave_wait over a real OAuth token outlives the 3-second revalidation, and a revoked grant ends it.
func TestOAuthWaitRevalidates(t *testing.T) {
	o := newOAuthT(t)
	bd := o.newBoard("Wait")
	cookie := o.session("fay@example.com", "fay-session")
	// make Fay a board member so waiting is allowed
	o.must(o.admin, "POST", "/boards/"+bd.id+"/members", map[string]any{"userId": o.userID("fay@example.com"), "role": "viewer"})
	verifier, challenge := pkce()
	client := o.register(oauthRedirect)
	code, _ := o.grant(cookie, o.params(client, challenge, ""), nil)
	_, tok := o.exchange(client, code, verifier)
	cs := o.mcpSession(tok["access_token"].(string), "")
	w, isErr, res := callTool(t, cs, "weave_wait", map[string]any{"board": bd.id, "timeoutSec": 5})
	if isErr || w["timedOut"] != true {
		t.Fatalf("wait over OAuth past the 3 s recheck: %v %v", w, res.Content)
	}
	go func() {
		time.Sleep(1 * time.Second)
		_, _ = o.d.Exec(`UPDATE oauth_grants SET revoked_at='2026-01-01T00:00:00Z'`)
	}()
	w, isErr, _ = callTool(t, cs, "weave_wait", map[string]any{"board": bd.id, "timeoutSec": 20})
	if !isErr || errCodeOf(w) != "unauthorized" {
		t.Fatalf("revoked mid-wait: %v", w)
	}
}

func (o *oauthT) userID(email string) string {
	var id string
	_ = o.d.QueryRow(`SELECT id FROM users WHERE email=?`, email).Scan(&id)
	return id
}
