package auth

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

func init() {
	web.RoutePublic("GET /oauth/authorize", oauthAuthorize)
	web.RoutePublic("POST /oauth/authorize", oauthAuthorize)

	ops.Register(ops.Op{Name: "oauth.grant.list", Summary: "List the apps connected to your account through OAuth (client, scopes, created, last used; never a token)", Method: "GET", Path: "/oauth/grants", UI: "GET /settings (Connected apps)"},
		func(e *ops.Env, _ NoInput) ([]OAuthGrantInfo, error) { return listGrants(e) })
	ops.Register(ops.Op{Name: "oauth.grant.revoke", Summary: "Disconnect an app: revoke an OAuth grant (all its access and refresh tokens stop working at once)", Method: "DELETE", Path: "/oauth/grants/{id}", UI: "POST /ui/settings/mcpapps/revoke"},
		func(e *ops.Env, in OAuthGrantRevokeIn) (OKOut, error) {
			var cid, cname string
			err := e.DB.QueryRowContext(e.Ctx, `SELECT g.client_id,c.name FROM oauth_grants g JOIN oauth_clients c ON c.id=g.client_id WHERE g.id=? AND g.user_id=? AND g.revoked_at IS NULL`, in.ID, e.User.UserID).Scan(&cid, &cname)
			if err != nil {
				return OKOut{}, ops.NotFound("connected app") // someone else's grant answers the same
			}
			if err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error { return revokeGrantTx(tx, e.Ctx, in.ID, nowStr()) }); err != nil {
				return OKOut{}, err
			}
			oauthAudit("revoke", "client", cid, "user", e.User.UserID, "grant", in.ID, "by", "user")
			return OKOut{OK: true}, nil
		})
	web.Route("POST /ui/settings/mcpapps/revoke", func(c *web.Ctx) error {
		c.R.SetPathValue("id", c.R.URL.Query().Get("grantId"))
		return settingsAction("oauth.grant.revoke", "mcpapps", nil)(c)
	})
}

// OAuthGrantInfo is one connected app.
type OAuthGrantInfo struct {
	ID           string   `json:"id" desc:"grant id (use it with oauth.grant.revoke)"`
	ClientName   string   `json:"clientName" desc:"the name the app gave itself when it registered (not verified)"`
	Scopes       []string `json:"scopes" desc:"mcp:read, mcp:write, mcp:admin as you consented"`
	RedirectHost string   `json:"redirectHost" desc:"where the app receives its authorization"`
	CreatedAt    string   `json:"createdAt"`
	LastUsedAt   *string  `json:"lastUsedAt,omitempty"`
	ExpiresAt    string   `json:"expiresAt" desc:"the refresh token's sliding expiry"`
}

type OAuthGrantRevokeIn struct {
	ID string `path:"id" desc:"grant id from oauth.grant.list"`
}

func listGrants(e *ops.Env) ([]OAuthGrantInfo, error) {
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT g.id,c.name,g.scopes,c.redirect_uris,g.created_at,g.last_used_at,g.expires_at FROM oauth_grants g JOIN oauth_clients c ON c.id=g.client_id
		WHERE g.user_id=? AND g.revoked_at IS NULL AND g.expires_at>? ORDER BY g.created_at DESC`, e.User.UserID, nowStr())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OAuthGrantInfo{}
	for rows.Next() {
		var g OAuthGrantInfo
		var sc, uris string
		var last sql.NullString
		if err := rows.Scan(&g.ID, &g.ClientName, &sc, &uris, &g.CreatedAt, &last, &g.ExpiresAt); err != nil {
			return nil, err
		}
		g.Scopes = strings.Fields(sc)
		if last.Valid {
			g.LastUsedAt = &last.String
		}
		g.RedirectHost = redirectHostOf(uris)
		out = append(out, g)
	}
	return out, rows.Err()
}

func redirectHostOf(rawJSON string) string {
	var us []string
	_ = json.Unmarshal([]byte(rawJSON), &us)
	if len(us) == 0 {
		return ""
	}
	if u, err := url.Parse(us[0]); err == nil {
		return u.Host
	}
	return ""
}

// ---- authorize + consent ----

type consentData struct {
	Error        string // fatal request problem: shown instead of the form, never redirected
	ClientName   string
	ClientNew    bool // never completed an authorization before
	RedirectHost string
	Loopback     bool
	Scopes       []string
	WantsWrite   bool
	WantsAdmin   bool
	AdminOK      bool // the signed-in person is an administrator
	UserName     string
	Fields       map[string]string
	CSRF         string
}

type authzParams struct {
	ClientID, RedirectURI, State, Challenge, ScopeRaw, Resource string
	Scopes                                                      []string
	client                                                      *oauthClient
}

func (p *authzParams) digest() string {
	return sha(p.ClientID + "\x00" + p.RedirectURI + "\x00" + p.State + "\x00" + p.Challenge + "\x00" + p.ScopeRaw + "\x00" + p.Resource)
}

// parseAuthz validates an authorization request. A request whose client or redirect URI cannot be trusted returns
// fatal (shown to the person, never redirected to); other problems return a redirectable OAuth error code.
func parseAuthz(e *ops.Env, v url.Values) (p *authzParams, fatal string, code, desc string) {
	p = &authzParams{ClientID: v.Get("client_id"), RedirectURI: v.Get("redirect_uri"), State: v.Get("state"),
		Challenge: v.Get("code_challenge"), ScopeRaw: v.Get("scope"), Resource: v.Get("resource")}
	cl, ok := loadClient(e, p.ClientID)
	if !ok {
		return p, "This app is not registered with Weave (registrations expire when unused). Start the connection again from the app.", "", ""
	}
	p.client = cl
	if _, ok := validRedirectURI(p.RedirectURI); !ok || !cl.allows(p.RedirectURI) {
		return p, "The app asked to return you to an address it did not register. Nothing was authorized.", "", ""
	}
	if v.Get("response_type") != "code" {
		return p, "", "unsupported_response_type", "only response_type=code is supported"
	}
	if v.Get("code_challenge_method") != "S256" || !challengeRe.MatchString(p.Challenge) {
		return p, "", "invalid_request", "PKCE with code_challenge_method=S256 is required"
	}
	if len(p.State) > 512 {
		return p, "", "invalid_request", "state is too long"
	}
	if p.Resource != "" && !sameResource(p.Resource, oauthResource(e)) {
		return p, "", "invalid_target", "unknown resource; use " + oauthResource(e)
	}
	p.Resource = oauthResource(e)
	sc, ok := parseScopes(p.ScopeRaw)
	if !ok {
		return p, "", "invalid_scope", "unknown scope; supported: mcp:read mcp:write mcp:admin"
	}
	p.Scopes = sc
	return p, "", "", ""
}

// sessionPrincipal is the signed-in human of this browser: only the session cookie counts here (an API key or an
// agent account can never authorize an app), whatever other credentials the request carries.
func sessionPrincipal(c *web.Ctx) *ops.Principal {
	r2 := c.R.Clone(c.R.Context())
	r2.Header = http.Header{}
	if ck := c.R.Header.Get("Cookie"); ck != "" {
		r2.Header.Set("Cookie", ck)
	}
	e2 := &ops.Env{Ctx: c.R.Context(), DB: c.Env.DB, Hub: c.Env.Hub, Svc: c.Env.Svc, Req: r2}
	p := ops.Authenticate(e2, r2)
	if p == nil || p.IsAgent {
		return nil
	}
	return p
}

const csrfTTL = 20 * time.Minute

func consentCSRF(e *ops.Env, userID, digest string) string {
	t := strconv.FormatInt(time.Now().Unix(), 10)
	return t + "." + mac(e, "oauth-consent:"+userID+":"+t+":"+digest)
}

func checkConsentCSRF(e *ops.Env, userID, digest, tok string) bool {
	t, sig, ok := strings.Cut(tok, ".")
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return false
	}
	if age := time.Since(time.Unix(n, 0)); age < -time.Minute || age > csrfTTL {
		return false
	}
	return hashEq(sig, mac(e, "oauth-consent:"+userID+":"+t+":"+digest))
}

func redirectError(w http.ResponseWriter, r *http.Request, p *authzParams, code, desc string) {
	u, _ := url.Parse(p.RedirectURI)
	q := u.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if p.State != "" {
		q.Set("state", p.State)
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Content-Security-Policy", oauthConsentBaseCSP)
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

// oauthConsentBaseCSP keeps full script/frame/connect lockdown on the consent page without form-action so
// Chromium/Safari can follow multi-hop client callbacks (e.g. www.cursor.com -> cursor.com -> app scheme)
// after POST /oauth/authorize. Server-side registered redirect_uri validation, HMAC CSRF, and script-src 'self'
// ensure the form submission target and redirect destination are still constrained to the registered client.
const oauthConsentBaseCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'"

func consentPage(c *web.Ctx, d *consentData, redirectURI string, status int) error {
	csp := oauthConsentBaseCSP
	if d.Error != "" {
		csp += "; form-action 'self'"
	}
	c.W.Header().Set("Content-Security-Policy", csp)
	c.W.Header().Set("Cache-Control", "no-store")
	c.W.Header().Set("Content-Type", "text/html; charset=utf-8")
	if status != 200 {
		c.W.WriteHeader(status)
	}
	return c.Render("auth_oauth.html", d)
}

func oauthAuthorize(c *web.Ctx) error {
	w, r, e := c.W, c.R, c.Env
	if !oauthEnabled(e) {
		http.NotFound(w, r)
		return nil
	}
	pruneOAuth(e, false)
	var v url.Values
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			return ops.Invalid("bad form")
		}
		v = r.PostForm
	} else {
		if len(r.URL.RawQuery) > 3000 {
			return consentPage(c, &consentData{Error: "The request is too large."}, "", 400)
		}
		v = r.URL.Query()
	}
	p, fatal, code, desc := parseAuthz(e, v)
	if fatal != "" {
		return consentPage(c, &consentData{Error: fatal}, "", 400)
	}
	if code != "" {
		oauthAudit("authorize", "client", p.ClientID, "outcome", code)
		redirectError(w, r, p, code, desc)
		return nil
	}
	u := sessionPrincipal(c)
	if u == nil {
		if r.Method == http.MethodPost {
			return consentPage(c, &consentData{Error: "Your session ended. Start the connection again from the app."}, "", 401)
		}
		// through the existing OIDC sign-in, then back here
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return nil
	}
	if r.Method == http.MethodGet {
		return renderConsent(c, p, u)
	}
	if !checkConsentCSRF(e, u.UserID, p.digest(), v.Get("csrf")) {
		return consentPage(c, &consentData{Error: "This approval form expired or was not issued to you. Start again from the app."}, "", 403)
	}
	if v.Get("decision") != "allow" {
		oauthAudit("consent", "client", p.ClientID, "user", u.UserID, "outcome", "denied")
		redirectError(w, r, p, "access_denied", "the user declined")
		return nil
	}
	granted := grantedScopes(p.Scopes, v.Get("access") == "read", v.Get("admin") == "1" && u.Role == "admin")
	cs := newSecret(tokPrefixCode)
	now := time.Now().UTC()
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO oauth_codes(code_hash,client_id,user_id,redirect_uri,challenge,scopes,resource,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			sha(cs), p.ClientID, u.UserID, p.RedirectURI, p.Challenge, strings.Join(granted, " "), p.Resource, ts(now), ts(now.Add(codeTTL))); err != nil {
			return err
		}
		_, err := tx.ExecContext(e.Ctx, `UPDATE oauth_clients SET last_used_at=? WHERE id=?`, ts(now), p.ClientID)
		return err
	})
	if err != nil {
		return err
	}
	oauthAudit("consent", "client", p.ClientID, "user", u.UserID, "outcome", "granted", "scopes", strings.Join(granted, ","))
	ru, _ := url.Parse(p.RedirectURI)
	q := ru.Query()
	q.Set("code", cs)
	if p.State != "" {
		q.Set("state", p.State)
	}
	q.Set("iss", oauthBase(e))
	ru.RawQuery = q.Encode()
	w.Header().Set("Content-Security-Policy", oauthConsentBaseCSP)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, ru.String(), http.StatusSeeOther)
	return nil
}

// grantedScopes: read always; write unless the person chose read-only; admin only when requested, ticked and allowed.
func grantedScopes(requested []string, readOnly, adminTicked bool) []string {
	out := []string{ScopeRead}
	if !readOnly && hasScope(requested, ScopeWrite) {
		out = append(out, ScopeWrite)
	}
	if !readOnly && adminTicked && hasScope(requested, ScopeAdmin) {
		out = append(out, ScopeAdmin)
	}
	return out
}

func renderConsent(c *web.Ctx, p *authzParams, u *ops.Principal) error {
	d := &consentData{ClientName: p.client.Name, ClientNew: !p.client.Used, Scopes: p.Scopes, UserName: u.Name,
		WantsWrite: hasScope(p.Scopes, ScopeWrite), WantsAdmin: hasScope(p.Scopes, ScopeAdmin), AdminOK: u.Role == "admin"}
	if ru, err := url.Parse(p.RedirectURI); err == nil {
		d.RedirectHost = ru.Host
		d.Loopback = isLoopbackHost(ru.Hostname())
	}
	d.Fields = map[string]string{"client_id": p.ClientID, "redirect_uri": p.RedirectURI, "state": p.State, "code_challenge": p.Challenge,
		"code_challenge_method": "S256", "scope": p.ScopeRaw, "resource": p.Resource, "response_type": "code"}
	d.CSRF = consentCSRF(c.Env, u.UserID, p.digest())
	return consentPage(c, d, p.RedirectURI, 200)
}
