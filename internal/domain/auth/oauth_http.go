package auth

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

// The machine endpoints of the authorization server: metadata (RFC 8414), registration (RFC 7591), token and
// revocation (RFC 7009). They are public by nature (a client has no session) and carry no cookies; CORS is
// opened for them deliberately (browser-based clients such as the MCP Inspector) and never for /oauth/authorize.

func init() {
	web.RoutePublic("GET /.well-known/oauth-authorization-server", oauthMetadata)
	web.RoutePublic("OPTIONS /.well-known/oauth-authorization-server", oauthPreflight)
	web.RoutePublic("POST /oauth/register", oauthRegister)
	web.RoutePublic("OPTIONS /oauth/register", oauthPreflight)
	web.RoutePublic("POST /oauth/token", oauthToken)
	web.RoutePublic("OPTIONS /oauth/token", oauthPreflight)
	web.RoutePublic("POST /oauth/revoke", oauthRevoke)
	web.RoutePublic("OPTIONS /oauth/revoke", oauthPreflight)
}

func corsOpen(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*") // no credentials are ever involved on these endpoints
	h.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Retry-After")
}

func oauthPreflight(c *web.Ctx) error {
	corsOpen(c.W)
	h := c.W.Header()
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
	h.Set("Access-Control-Max-Age", "600")
	c.W.WriteHeader(http.StatusNoContent)
	return nil
}

func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthErr(w http.ResponseWriter, status int, code, desc string) {
	corsOpen(w)
	jsonOut(w, status, map[string]string{"error": code, "error_description": desc})
}

func oauthMetadata(c *web.Ctx) error {
	if !oauthEnabled(c.Env) {
		http.NotFound(c.W, c.R)
		return nil
	}
	b := oauthBase(c.Env)
	corsOpen(c.W)
	c.W.Header().Set("Cache-Control", "public, max-age=300")
	c.W.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(c.W).Encode(map[string]any{
		"issuer":                                         b,
		"authorization_endpoint":                         b + "/oauth/authorize",
		"token_endpoint":                                 b + "/oauth/token",
		"registration_endpoint":                          b + "/oauth/register",
		"revocation_endpoint":                            b + "/oauth/revoke",
		"scopes_supported":                               []string{ScopeRead, ScopeWrite, ScopeAdmin},
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	})
	return nil
}

// cleanName strips control and bidi-override characters and bounds the length of a self-declared client name.
func cleanName(s string) string {
	var sb strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == ' ' || r == ' ' {
			continue
		}
		if n++; n > 80 {
			break
		}
		sb.WriteRune(r)
	}
	if out := strings.TrimSpace(sb.String()); out != "" {
		return out
	}
	return "Unnamed app"
}

func oauthRegister(c *web.Ctx) error {
	w, r := c.W, c.R
	if !oauthEnabled(c.Env) {
		http.NotFound(w, r)
		return nil
	}
	pruneOAuth(c.Env, true)
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var in struct {
		ClientName    string   `json:"client_name"`
		RedirectURIs  []string `json:"redirect_uris"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		oauthErr(w, 400, "invalid_client_metadata", "body must be a JSON object of at most 16 KiB")
		return nil
	}
	if in.AuthMethod != "" && in.AuthMethod != "none" {
		oauthErr(w, 400, "invalid_client_metadata", "only public clients are supported: token_endpoint_auth_method must be none")
		return nil
	}
	for _, g := range in.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			oauthErr(w, 400, "invalid_client_metadata", "unsupported grant type "+g)
			return nil
		}
	}
	for _, t := range in.ResponseTypes {
		if t != "code" {
			oauthErr(w, 400, "invalid_client_metadata", "only response_type code is supported")
			return nil
		}
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > 8 {
		oauthErr(w, 400, "invalid_redirect_uri", "give 1 to 8 redirect_uris")
		return nil
	}
	seen := map[string]bool{}
	var uris []string
	for _, u := range in.RedirectURIs {
		if _, ok := validRedirectURI(u); !ok {
			oauthErr(w, 400, "invalid_redirect_uri", "redirect URIs must be https, or http on 127.0.0.1, [::1] or localhost, with no fragment")
			return nil
		}
		if !seen[u] {
			seen[u] = true
			uris = append(uris, u)
		}
	}
	evictUnusedClients(c.Env)
	raw, _ := json.Marshal(uris)
	id := "wc_" + db.Token(16)
	name := cleanName(in.ClientName)
	now := nowStr()
	if _, err := c.Env.DB.ExecContext(c.Env.Ctx, `INSERT INTO oauth_clients(id,name,redirect_uris,created_at) VALUES(?,?,?,?)`, id, name, string(raw), now); err != nil {
		return err
	}
	oauthAudit("register", "client", id, "name", quote(name))
	corsOpen(w)
	jsonOut(w, 201, map[string]any{
		"client_id": id, "client_id_issued_at": time.Now().Unix(), "client_name": name, "redirect_uris": uris,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}, "token_endpoint_auth_method": "none",
	})
	return nil
}

// evictUnusedClients keeps room for a new registration: only never-used clients count against WEAVE_OAUTH_MAX_CLIENTS,
// and when they fill the cap the oldest are dropped (a client with a grant or an issued code is never evicted), so one
// address registering in a loop cannot lock everyone else out.
func evictUnusedClients(e *ops.Env) {
	lim := maxClients()
	if lim <= 0 {
		return
	}
	var n int64
	_ = e.DB.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM oauth_clients WHERE last_used_at IS NULL AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id=oauth_clients.id)`).Scan(&n)
	if n < lim {
		return
	}
	_, _ = e.DB.ExecContext(e.Ctx, `DELETE FROM oauth_clients WHERE id IN (SELECT id FROM oauth_clients WHERE last_used_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id=oauth_clients.id) ORDER BY created_at ASC, rowid ASC LIMIT ?)`, n-lim+1)
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

type tokenOut struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func oauthToken(c *web.Ctx) error {
	w, r, e := c.W, c.R, c.Env
	if !oauthEnabled(e) {
		http.NotFound(w, r)
		return nil
	}
	pruneOAuth(e, false)
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthErr(w, 400, "invalid_request", "send application/x-www-form-urlencoded parameters")
		return nil
	}
	f := r.PostForm // never the query string: parameters travel in the body only
	clientID := f.Get("client_id")
	if clientID == "" {
		if u, pw, ok := r.BasicAuth(); ok && pw == "" && u != "" {
			clientID = u
		}
	}
	if _, ok := loadClient(e, clientID); !ok {
		oauthErr(w, 401, "invalid_client", "unknown client_id (registrations expire when unused: register again)")
		return nil
	}
	if res := f.Get("resource"); res != "" && !sameResource(res, oauthResource(e)) {
		oauthErr(w, 400, "invalid_target", "unknown resource; use "+oauthResource(e))
		return nil
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		return tokenFromCode(c, f, clientID)
	case "refresh_token":
		return tokenFromRefresh(c, f, clientID)
	}
	oauthErr(w, 400, "unsupported_grant_type", "use authorization_code or refresh_token")
	return nil
}

func tokenFromCode(c *web.Ctx, f url.Values, clientID string) error {
	w, e := c.W, c.Env
	code := f.Get("code")
	if !strings.HasPrefix(code, tokPrefixCode) || len(code) > 200 {
		oauthErr(w, 400, "invalid_grant", "unknown or expired authorization code")
		return nil
	}
	h := sha(code)
	var out *tokenOut
	var errCode, errDesc string
	var audit []any
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		out, errCode = nil, ""
		var cid, uid, ruri, chal, scopes, res, exp string
		var used, gid sql.NullString
		err := tx.QueryRowContext(e.Ctx, `SELECT client_id,user_id,redirect_uri,challenge,scopes,resource,expires_at,used_at,grant_id FROM oauth_codes WHERE code_hash=?`, h).
			Scan(&cid, &uid, &ruri, &chal, &scopes, &res, &exp, &used, &gid)
		if err != nil {
			errCode, errDesc = "invalid_grant", "unknown or expired authorization code"
			return nil
		}
		if used.Valid { // reuse: whatever this code produced is revoked
			if gid.Valid {
				if err := revokeGrantTx(tx, e.Ctx, gid.String, nowStr()); err != nil {
					return err
				}
			}
			audit = []any{"outcome", "code_reuse", "client", clientID, "user", uid}
			errCode, errDesc = "invalid_grant", "authorization code already used"
			return nil
		}
		// consumed on first presentation, valid or not
		ur, err := tx.ExecContext(e.Ctx, `UPDATE oauth_codes SET used_at=? WHERE code_hash=? AND used_at IS NULL`, nowStr(), h)
		if err != nil {
			return err
		}
		if n, _ := ur.RowsAffected(); n != 1 { // lost a race for the same code: treat as reuse
			errCode, errDesc = "invalid_grant", "authorization code already used"
			return nil
		}
		switch {
		case expired(exp):
			errCode, errDesc = "invalid_grant", "authorization code expired"
		case !hashEq(cid, clientID):
			errCode, errDesc = "invalid_grant", "code was issued to a different client"
		case !hashEq(ruri, f.Get("redirect_uri")):
			errCode, errDesc = "invalid_grant", "redirect_uri does not match the authorization request"
		case !pkceOK(f.Get("code_verifier"), chal):
			errCode, errDesc = "invalid_grant", "PKCE verification failed"
		}
		if errCode != "" {
			audit = []any{"outcome", errCode + ":" + errDesc, "client", clientID, "user", uid}
			return nil
		}
		p, ok := userPrincipal(e, uid)
		if !ok {
			errCode, errDesc = "invalid_grant", "the account can no longer authorize"
			return nil
		}
		sc := strings.Fields(scopes)
		if p.Role != "admin" {
			var keep []string
			for _, s := range sc {
				if s != ScopeAdmin {
					keep = append(keep, s)
				}
			}
			sc = keep
		}
		now := nowStr()
		// a person re-authorizing the same client replaces the earlier grant (same installation)
		rows, err := tx.QueryContext(e.Ctx, `SELECT id FROM oauth_grants WHERE user_id=? AND client_id=? AND revoked_at IS NULL`, uid, clientID)
		if err != nil {
			return err
		}
		var olds []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				olds = append(olds, id)
			}
		}
		rows.Close()
		for _, id := range olds {
			if err := revokeGrantTx(tx, e.Ctx, id, now); err != nil {
				return err
			}
		}
		g := db.NewID()
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO oauth_grants(id,user_id,client_id,scopes,resource,created_at,expires_at) VALUES(?,?,?,?,?,?,?)`,
			g, uid, clientID, strings.Join(sc, " "), res, now, ts(time.Now().Add(refreshTTL()))); err != nil {
			return err
		}
		at, rt, err := issueTokensTx(tx, e.Ctx, g)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(e.Ctx, `UPDATE oauth_codes SET grant_id=? WHERE code_hash=?`, g, h); err != nil {
			return err
		}
		out = &tokenOut{at, "Bearer", int(accessTTL().Seconds()), rt, strings.Join(sc, " ")}
		audit = []any{"outcome", "issued", "client", clientID, "user", uid, "grant", g, "scopes", strings.Join(sc, ",")}
		return nil
	})
	if err != nil {
		return err
	}
	oauthAudit("token", append([]any{"grant_type", "authorization_code"}, audit...)...)
	return tokenReply(w, out, errCode, errDesc)
}

func tokenReply(w http.ResponseWriter, out *tokenOut, errCode, errDesc string) error {
	if out == nil {
		oauthErr(w, 400, errCode, errDesc)
		return nil
	}
	corsOpen(w)
	jsonOut(w, 200, out)
	return nil
}

func tokenFromRefresh(c *web.Ctx, f url.Values, clientID string) error {
	w, e := c.W, c.Env
	rt := f.Get("refresh_token")
	if !strings.HasPrefix(rt, tokPrefixRefresh) || len(rt) > 200 {
		oauthErr(w, 400, "invalid_grant", "unknown or expired refresh token")
		return nil
	}
	h := sha(rt)
	var out *tokenOut
	var errCode, errDesc string
	var audit []any
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		out, errCode = nil, ""
		var tid, gid, gcid, uid, scopes, gexp, texp string
		var used, grev sql.NullString
		err := tx.QueryRowContext(e.Ctx, `SELECT t.id,t.grant_id,g.client_id,g.user_id,g.scopes,g.expires_at,t.expires_at,t.used_at,g.revoked_at
			FROM oauth_tokens t JOIN oauth_grants g ON g.id=t.grant_id WHERE t.token_hash=? AND t.kind='refresh'`, h).
			Scan(&tid, &gid, &gcid, &uid, &scopes, &gexp, &texp, &used, &grev)
		if err != nil {
			errCode, errDesc = "invalid_grant", "unknown or expired refresh token"
			return nil
		}
		if !hashEq(gcid, clientID) {
			errCode, errDesc = "invalid_grant", "refresh token belongs to a different client"
			return nil
		}
		if grev.Valid || expired(gexp) || expired(texp) {
			errCode, errDesc = "invalid_grant", "refresh token expired or revoked"
			return nil
		}
		if used.Valid { // a rotated token came back: assume theft and revoke the whole family
			if err := revokeGrantTx(tx, e.Ctx, gid, nowStr()); err != nil {
				return err
			}
			audit = []any{"outcome", "refresh_reuse_revoked", "client", clientID, "user", uid, "grant", gid}
			errCode, errDesc = "invalid_grant", "refresh token already used; the grant was revoked, authorize again"
			return nil
		}
		up, ok := userPrincipal(e, uid)
		if !ok {
			errCode, errDesc = "invalid_grant", "the account can no longer authorize"
			return nil
		}
		effScopes := strings.Fields(scopes)
		if up.Role != "admin" {
			keep := effScopes[:0:0]
			for _, x := range effScopes {
				if x != ScopeAdmin {
					keep = append(keep, x)
				}
			}
			effScopes = keep
		}
		if s := f.Get("scope"); s != "" {
			for _, x := range strings.Fields(s) {
				if !hasScope(strings.Fields(scopes), x) {
					errCode, errDesc = "invalid_scope", "scope exceeds the grant"
					return nil
				}
			}
		}
		res, err := tx.ExecContext(e.Ctx, `UPDATE oauth_tokens SET used_at=? WHERE id=? AND used_at IS NULL`, nowStr(), tid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 { // a concurrent use of the same refresh token: reuse, revoke the family
			if err := revokeGrantTx(tx, e.Ctx, gid, nowStr()); err != nil {
				return err
			}
			audit = []any{"outcome", "refresh_reuse_revoked", "client", clientID, "user", uid, "grant", gid}
			errCode, errDesc = "invalid_grant", "refresh token already used; the grant was revoked, authorize again"
			return nil
		}
		at, nrt, err := issueTokensTx(tx, e.Ctx, gid)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(e.Ctx, `UPDATE oauth_grants SET last_used_at=? WHERE id=?`, nowStr(), gid); err != nil {
			return err
		}
		out = &tokenOut{at, "Bearer", int(accessTTL().Seconds()), nrt, strings.Join(effScopes, " ")}
		audit = []any{"outcome", "refreshed", "client", clientID, "user", uid, "grant", gid}
		return nil
	})
	if err != nil {
		return err
	}
	if audit != nil {
		oauthAudit("token", append([]any{"grant_type", "refresh_token"}, audit...)...)
	}
	return tokenReply(w, out, errCode, errDesc)
}

// oauthRevoke implements RFC 7009. It always answers 200 (no oracle); revoking either token revokes the grant.
func oauthRevoke(c *web.Ctx) error {
	w, r, e := c.W, c.R, c.Env
	if !oauthEnabled(e) {
		http.NotFound(w, r)
		return nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthErr(w, 400, "invalid_request", "send application/x-www-form-urlencoded parameters")
		return nil
	}
	tok := r.PostForm.Get("token")
	if tok != "" && len(tok) <= 200 {
		var gid, cid, uid string
		err := e.DB.QueryRowContext(e.Ctx, `SELECT g.id,g.client_id,g.user_id FROM oauth_tokens t JOIN oauth_grants g ON g.id=t.grant_id WHERE t.token_hash=?`, sha(tok)).Scan(&gid, &cid, &uid)
		if err == nil && hashEq(cid, r.PostForm.Get("client_id")) {
			_ = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error { return revokeGrantTx(tx, e.Ctx, gid, nowStr()) })
			oauthAudit("revoke", "client", cid, "user", uid, "grant", gid, "by", "client")
		}
	}
	corsOpen(w)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	return nil
}
