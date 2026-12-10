package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

type OIDCInfo struct {
	Enabled  bool   `json:"enabled"`
	LoginURL string `json:"loginUrl,omitempty"`
}
type OIDCAuthorizeOut struct {
	URL   string `json:"url" desc:"redirect the browser here"`
	State string `json:"state"`
	// Verifier is the PKCE code verifier (S256). The browser flow keeps it in a cookie; API
	// callers pass it back as code_verifier on the callback.
	Verifier string `json:"verifier"`
}
type OIDCCallbackIn struct {
	Code     string `query:"code" required:"true"`
	State    string `query:"state" required:"true"`
	Verifier string `query:"code_verifier" desc:"PKCE verifier returned by auth.oidc.authorize"`
}
type OIDCSettings struct {
	Issuer        string   `json:"issuer"`
	ClientID      string   `json:"clientId"`
	HasSecret     bool     `json:"hasSecret"`
	Scopes        string   `json:"scopes"`
	EmailClaim    string   `json:"emailClaim"`
	NameClaim     string   `json:"nameClaim"`
	UsernameClaim string   `json:"usernameClaim"`
	GroupsClaim   string   `json:"groupsClaim" desc:"ID-token claim holding the user's groups (default groups)"`
	AdminGroup    string   `json:"adminGroup" desc:"group granting the admin role (default weave-admins)"`
	UserGroup     string   `json:"userGroup" desc:"group granting boardUser (default weave-users)"`
	WorkerGroup   string   `json:"workerGroup" desc:"group granting worker (default weave-workers)"`
	GuestGroup    string   `json:"guestGroup" desc:"group granting guest (default weave-guests)"`
	RequireGroup  bool     `json:"requireGroup" desc:"deny sign-in unless the user is in one of the role groups"`
	TeamPrefix    string   `json:"teamPrefix" desc:"groups with this prefix sync into Weave user groups (default weave-team-)"`
	AutoProvision bool     `json:"autoProvision"`
	RedirectURL   string   `json:"redirectUrl"`
	FromEnv       []string `json:"fromEnv" desc:"keys currently overridden by WEAVE_OIDC_* environment variables"`
}
type OIDCSettingsIn struct {
	Issuer        *string `json:"issuer"`
	ClientID      *string `json:"clientId"`
	ClientSecret  *string `json:"clientSecret" desc:"write-only"`
	Scopes        *string `json:"scopes" desc:"space separated, default \"openid profile email groups\""`
	EmailClaim    *string `json:"emailClaim"`
	NameClaim     *string `json:"nameClaim"`
	UsernameClaim *string `json:"usernameClaim"`
	GroupsClaim   *string `json:"groupsClaim"`
	AdminGroup    *string `json:"adminGroup"`
	UserGroup     *string `json:"userGroup"`
	WorkerGroup   *string `json:"workerGroup"`
	GuestGroup    *string `json:"guestGroup"`
	RequireGroup  *bool   `json:"requireGroup"`
	TeamPrefix    *string `json:"teamPrefix"`
	AutoProvision *bool   `json:"autoProvision"`
}

func cfgBool(e *ops.Env, key string, def bool) bool {
	v := strings.ToLower(GetConfig(e, key))
	if v == "" {
		return def
	}
	return v == "true" || v == "1" || v == "yes"
}

func cfgDefault(e *ops.Env, key, def string) string {
	if v := GetConfig(e, key); v != "" {
		return v
	}
	return def
}

func oidcEnabled(e *ops.Env) bool {
	return GetConfig(e, "oidc.issuer") != "" && GetConfig(e, "oidc.clientId") != "" && GetConfig(e, "oidc.clientSecret") != ""
}

func redirectURL(e *ops.Env) string {
	return strings.TrimRight(cfgOf(e).BaseURL, "/") + "/auth/oidc/callback"
}

var (
	provMu    sync.Mutex
	providers = map[string]*oidc.Provider{}
)

func oidcCtx(e *ops.Env) context.Context {
	return oidcCtxFrom(e.Ctx, e)
}

func oidcCtxFrom(ctx context.Context, e *ops.Env) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if hc := cfgOf(e).OIDCHTTPClient; hc != nil {
		ctx = oidc.ClientContext(ctx, hc)
		ctx = context.WithValue(ctx, oauth2.HTTPClient, hc)
	}
	return ctx
}

func provider(ctx context.Context, e *ops.Env, issuer string) (*oidc.Provider, error) {
	key := issuer
	if hc := cfgOf(e).OIDCHTTPClient; hc != nil {
		key = fmt.Sprintf("%s\x00%p", issuer, hc)
	}
	provMu.Lock()
	p, ok := providers[key]
	provMu.Unlock()
	if ok {
		return p, nil
	}
	cctx, cancel := context.WithTimeout(oidcCtxFrom(ctx, e), 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(cctx, issuer)
	if err != nil {
		return nil, err
	}
	provMu.Lock()
	providers[key] = p
	provMu.Unlock()
	return p, nil
}

func oauthConfig(e *ops.Env, p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{ClientID: GetConfig(e, "oidc.clientId"), ClientSecret: GetConfig(e, "oidc.clientSecret"), Endpoint: p.Endpoint(), RedirectURL: redirectURL(e),
		Scopes: strings.Fields(cfgDefault(e, "oidc.scopes", "openid profile email groups"))}
}

func mac(e *ops.Env, s string) string {
	h := hmac.New(sha256.New, secretKey(e))
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

const (
	oidcStateTTL         = 10 * time.Minute
	oidcConsumedStateTTL = 15 * time.Minute
	maxConsumedStates    = 10000
)

var (
	consumedStateMu sync.Mutex
	consumedStates  = map[string]time.Time{}
)

// newState returns a signed, expiring state value; the nonce is derived from it.
func newState(e *ops.Env) string {
	body := base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(time.Now().Unix(), 10) + "." + db.Token(12)))
	return body + "." + mac(e, "state:"+body)
}

func checkState(e *ops.Env, state string) bool {
	body, sig, ok := strings.Cut(state, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(mac(e, "state:"+body))) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	ts, _, _ := strings.Cut(string(raw), ".")
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	age := time.Since(time.Unix(n, 0))
	return age >= -time.Minute && age < oidcStateTTL
}

// consumeState verifies the signed, non-expired state and marks it single-use so
// replaying the same state value within its lifetime is rejected.
func consumeState(e *ops.Env, state string) bool {
	if !checkState(e, state) {
		return false
	}
	now := time.Now()
	key := sha(state)
	consumedStateMu.Lock()
	defer consumedStateMu.Unlock()
	for k, exp := range consumedStates {
		if !now.Before(exp) {
			delete(consumedStates, k)
		}
	}
	if exp, used := consumedStates[key]; used && now.Before(exp) {
		return false
	}
	if len(consumedStates) >= maxConsumedStates {
		var oldestK string
		var oldestT time.Time
		for k, exp := range consumedStates {
			if oldestK == "" || exp.Before(oldestT) {
				oldestK, oldestT = k, exp
			}
		}
		if oldestK != "" {
			delete(consumedStates, oldestK)
		}
	}
	consumedStates[key] = now.Add(oidcConsumedStateTTL)
	return true
}

func claimString(c map[string]any, key string) string {
	if key == "" {
		return ""
	}
	s, _ := c[key].(string)
	return strings.TrimSpace(s)
}

// claimStrings returns a claim as a string list (accepts a string or an array).
func claimStrings(c map[string]any, key string) []string {
	switch v := c[key].(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			if t, ok := x.(string); ok {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

// roleRank orders Weave roles; the highest-ranked matching group wins.
var roleRank = map[string]int{"guest": 1, "worker": 2, "boardUser": 3, "admin": 4}

// groupAccess derives the Weave role and team-group names from the IdP groups claim.
// ok=false means sign-in must be denied (requireGroup set and no role group matched).
func groupAccess(e *ops.Env, claims map[string]any) (role string, teams []string, ok bool) {
	groups := claimStrings(claims, cfgDefault(e, "oidc.groupsClaim", "groups"))
	byGroup := map[string]string{
		cfgDefault(e, "oidc.adminGroup", "weave-admins"):   "admin",
		cfgDefault(e, "oidc.userGroup", "weave-users"):     "boardUser",
		cfgDefault(e, "oidc.workerGroup", "weave-workers"): "worker",
		cfgDefault(e, "oidc.guestGroup", "weave-guests"):   "guest",
	}
	prefix := cfgDefault(e, "oidc.teamPrefix", "weave-team-")
	seen := map[string]bool{}
	for _, g := range groups {
		if r, hit := byGroup[g]; hit && roleRank[r] > roleRank[role] {
			role = r
		}
		if prefix != "" && strings.HasPrefix(g, prefix) && len(g) > len(prefix) && !seen[g] {
			seen[g] = true
			teams = append(teams, strings.TrimPrefix(g, prefix))
		}
	}
	if role == "" {
		if cfgBool(e, "oidc.requireGroup", false) {
			return "", nil, false
		}
		role = "boardUser"
	}
	return role, teams, true
}

// syncTeams makes the user's membership of OIDC-managed groups match the claim.
// Groups created here are marked source='oidc'; local groups are only added to, never removed from.
func syncTeams(e *ops.Env, userID string, teams []string) {
	_ = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		want := map[string]bool{}
		now := db.Now()
		for _, name := range teams {
			var id string
			err := tx.QueryRowContext(e.Ctx, `SELECT id FROM user_groups WHERE name=? COLLATE NOCASE`, name).Scan(&id)
			if err == sql.ErrNoRows {
				if _, err = tx.ExecContext(e.Ctx, `INSERT OR IGNORE INTO user_groups(id,name,source,created_at) VALUES(?,?, 'oidc', ?)`, db.NewID(), name, now); err != nil {
					continue
				}
				if err = tx.QueryRowContext(e.Ctx, `SELECT id FROM user_groups WHERE name=? COLLATE NOCASE`, name).Scan(&id); err != nil {
					continue
				}
			} else if err != nil {
				continue
			}
			want[id] = true
			if _, err := tx.ExecContext(e.Ctx, `INSERT OR IGNORE INTO user_group_members(group_id,user_id) VALUES(?,?)`, id, userID); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(e.Ctx, `SELECT g.id FROM user_group_members m JOIN user_groups g ON g.id=m.group_id WHERE m.user_id=? AND g.source='oidc'`, userID)
		if err != nil {
			return err
		}
		var drop []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil && !want[id] {
				drop = append(drop, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, id := range drop {
			if _, err := tx.ExecContext(e.Ctx, `DELETE FROM user_group_members WHERE group_id=? AND user_id=?`, id, userID); err != nil {
				return err
			}
		}
		return nil
	})
}

// OIDCLogin maps verified ID-token claims to a local user (provisioning one when
// allowed) and issues a session. Exported for tests and alternative flows.
func OIDCLogin(e *ops.Env, subject string, claims map[string]any) (LoginOut, error) {
	email := strings.ToLower(claimString(claims, cfgDefault(e, "oidc.emailClaim", "email")))
	if email == "" || subject == "" {
		return LoginOut{}, ops.Invalid("identity provider did not return an email address")
	}
	if emailUnverified(claims["email_verified"]) {
		return LoginOut{}, ops.Forbidden()
	}
	name := claimString(claims, cfgDefault(e, "oidc.nameClaim", "name"))
	hasName := name != ""
	if name == "" {
		name, _, _ = strings.Cut(email, "@")
	}
	username := claimString(claims, cfgDefault(e, "oidc.usernameClaim", "preferred_username"))
	role, teams, allowed := groupAccess(e, claims)
	if !allowed {
		return LoginOut{}, ops.Forbidden()
	}

	var a acct
	const cols = `SELECT id,email,name,is_deactivated,terms_signature FROM users WHERE deleted_at IS NULL AND is_agent=0 AND `
	// 1. the stable identity (issuer|sub) always wins
	err := e.DB.QueryRowContext(e.Ctx, cols+`oidc_sub=? LIMIT 1`, subject).Scan(&a.ID, &a.Email, &a.Name, &a.Deactivated, &a.TermsSig)
	if err == sql.ErrNoRows {
		// 2. otherwise link by e-mail, but only an account that is not yet bound to an identity
		var bound sql.NullString
		err = e.DB.QueryRowContext(e.Ctx, `SELECT id,email,name,is_deactivated,terms_signature,oidc_sub FROM users WHERE deleted_at IS NULL AND is_agent=0 AND email=? LIMIT 1`, email).
			Scan(&a.ID, &a.Email, &a.Name, &a.Deactivated, &a.TermsSig, &bound)
		if err == nil {
			if bound.Valid && bound.String != "" {
				return LoginOut{}, deniedRebind(a.ID, email, subject)
			}
			if a.Deactivated {
				return LoginOut{}, ops.Forbidden()
			}
			r, uerr := e.DB.ExecContext(e.Ctx, `UPDATE users SET oidc_sub=?,is_sso=1 WHERE id=? AND oidc_sub IS NULL`, subject, a.ID)
			if uerr != nil {
				return LoginOut{}, uerr
			}
			if n, _ := r.RowsAffected(); n != 1 { // lost a race with another login: the account is bound now
				return LoginOut{}, deniedRebind(a.ID, email, subject)
			}
		}
	}
	switch {
	case err == sql.ErrNoRows:
		if !cfgBool(e, "oidc.autoProvision", true) {
			return LoginOut{}, ops.Forbidden()
		}
		var un any
		if v, _ := cleanUsername(username); v != nil {
			var n int
			_ = e.DB.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM users WHERE username=?`, v).Scan(&n)
			if n == 0 {
				un = v
			}
		}
		a.ID = db.NewID()
		if _, err := e.DB.ExecContext(e.Ctx, `INSERT INTO users(id,email,username,name,role,is_sso,is_email_verified,oidc_sub,subscribe_own_cards,created_at) VALUES(?,?,?,?,?,1,1,?,1,?)`, // people watch the cards they create by default (migration 0102)
			a.ID, email, un, name, role, subject, db.Now()); err != nil {
			return LoginOut{}, err
		}
	case err != nil:
		return LoginOut{}, err
	default:
		if a.Deactivated {
			return LoginOut{}, ops.Forbidden()
		}
		err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			if hasName && name != a.Name { // the identity provider owns the display name
				if _, err := tx.ExecContext(e.Ctx, `UPDATE users SET name=?,updated_at=? WHERE id=?`, name, db.Now(), a.ID); err != nil {
					return err
				}
			}
			// roles are owned by the identity provider: apply on every login (never demote the last admin)
			var cur string
			if err := tx.QueryRowContext(e.Ctx, `SELECT role FROM users WHERE id=?`, a.ID).Scan(&cur); err != nil {
				return err
			}
			if cur != role && !(cur == "admin" && countOtherAdmins(e.Ctx, tx, a.ID) == 0) {
				if _, err := tx.ExecContext(e.Ctx, `UPDATE users SET role=? WHERE id=?`, role, a.ID); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return LoginOut{}, err
		}
	}
	syncTeams(e, a.ID, teams)
	return completeLogin(e, a)
}

// deniedRebind refuses a sign-in whose e-mail matches an account that is already linked to a
// different identity (reassigned mailbox, second tenant, IdP-side e-mail change). An admin
// must run user.relink (or `weave admin relink`) before the new identity can take the account.
func deniedRebind(userID, email, subject string) error {
	log.Printf("auth: AUDIT oidc login denied: %s matches user %s which is linked to a different identity (presented %q); relink required", email, userID, subject)
	return &ops.Error{Status: 403, Code: "forbidden", Msg: "This account is linked to a different identity. Ask an administrator to relink it."}
}

// emailUnverified is true only when the provider explicitly says the address is NOT verified
// (bool false or the string "false", as some IdPs send); an absent claim is tolerated.
func emailUnverified(v any) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "false")
	}
	return false
}

func settingsOut(e *ops.Env) OIDCSettings {
	s := OIDCSettings{Issuer: GetConfig(e, "oidc.issuer"), ClientID: GetConfig(e, "oidc.clientId"),
		HasSecret: GetConfig(e, "oidc.clientSecret") != "", Scopes: cfgDefault(e, "oidc.scopes", "openid profile email groups"),
		EmailClaim: cfgDefault(e, "oidc.emailClaim", "email"), NameClaim: cfgDefault(e, "oidc.nameClaim", "name"),
		UsernameClaim: cfgDefault(e, "oidc.usernameClaim", "preferred_username"), GroupsClaim: cfgDefault(e, "oidc.groupsClaim", "groups"), AdminGroup: cfgDefault(e, "oidc.adminGroup", "weave-admins"),
		UserGroup:   cfgDefault(e, "oidc.userGroup", "weave-users"),
		WorkerGroup: cfgDefault(e, "oidc.workerGroup", "weave-workers"), GuestGroup: cfgDefault(e, "oidc.guestGroup", "weave-guests"),
		RequireGroup: cfgBool(e, "oidc.requireGroup", false), TeamPrefix: cfgDefault(e, "oidc.teamPrefix", "weave-team-"),
		AutoProvision: cfgBool(e, "oidc.autoProvision", true), RedirectURL: redirectURL(e), FromEnv: []string{}}
	for _, k := range []string{"issuer", "clientId", "clientSecret", "scopes", "emailClaim", "nameClaim", "usernameClaim", "groupsClaim", "adminGroup", "userGroup", "workerGroup", "guestGroup", "requireGroup", "teamPrefix", "autoProvision"} {
		if envSet(e, "oidc."+k) {
			s.FromEnv = append(s.FromEnv, k)
		}
	}
	return s
}

func init() {
	ops.Register(ops.Op{Name: "auth.oidc.info", Summary: "Whether single sign-on is available", Method: "GET", Path: "/auth/oidc", Auth: ops.AuthPublic, UI: "GET /login (SSO button)"},
		func(e *ops.Env, _ NoInput) (OIDCInfo, error) {
			if !oidcEnabled(e) {
				return OIDCInfo{}, nil
			}
			return OIDCInfo{Enabled: true, LoginURL: "/auth/oidc/login"}, nil
		})

	ops.Register(ops.Op{Name: "auth.oidc.authorize", Summary: "Build the identity-provider authorization URL (browser flow)", Method: "GET", Path: "/auth/oidc/authorize", Auth: ops.AuthPublic, UI: "GET /auth/oidc/login"},
		func(e *ops.Env, _ NoInput) (OIDCAuthorizeOut, error) {
			if !oidcEnabled(e) {
				return OIDCAuthorizeOut{}, ops.NotFound("sso")
			}
			p, err := provider(e.Ctx, e, GetConfig(e, "oidc.issuer"))
			if err != nil {
				return OIDCAuthorizeOut{}, ops.Conflict("identity provider unreachable: " + err.Error())
			}
			st := newState(e)
			verifier := oauth2.GenerateVerifier()
			return OIDCAuthorizeOut{URL: oauthConfig(e, p).AuthCodeURL(st, oidc.Nonce(mac(e, "nonce:"+st)), oauth2.S256ChallengeOption(verifier)), State: st, Verifier: verifier}, nil
		})

	ops.Register(ops.Op{Name: "auth.oidc.callback", Summary: "Complete SSO: exchange the code, provision/link the user and return a session token", Method: "GET", Path: "/auth/oidc/callback", Auth: ops.AuthPublic, UI: "GET /auth/oidc/callback"},
		func(e *ops.Env, in OIDCCallbackIn) (LoginOut, error) {
			if !oidcEnabled(e) {
				return LoginOut{}, ops.NotFound("sso")
			}
			if !consumeState(e, in.State) {
				return LoginOut{}, ops.Invalid("invalid or expired state")
			}
			p, err := provider(e.Ctx, e, GetConfig(e, "oidc.issuer"))
			if err != nil {
				return LoginOut{}, ops.Conflict("identity provider unreachable")
			}
			cctx := oidcCtx(e)
			oc := oauthConfig(e, p)
			var xopts []oauth2.AuthCodeOption
			if in.Verifier != "" {
				xopts = append(xopts, oauth2.VerifierOption(in.Verifier))
			}
			tok, err := oc.Exchange(cctx, in.Code, xopts...)
			if err != nil {
				return LoginOut{}, ops.Invalid("code exchange failed")
			}
			raw, _ := tok.Extra("id_token").(string)
			idt, err := p.Verifier(&oidc.Config{ClientID: oc.ClientID}).Verify(cctx, raw)
			if err != nil {
				return LoginOut{}, ops.Invalid("invalid id_token")
			}
			if idt.Nonce != mac(e, "nonce:"+in.State) {
				return LoginOut{}, ops.Invalid("nonce mismatch")
			}
			claims := map[string]any{}
			if err := idt.Claims(&claims); err != nil {
				return LoginOut{}, err
			}
			// supplement with userinfo when the id_token lacks the email or the groups claim
			if _, hasGroups := claims[cfgDefault(e, "oidc.groupsClaim", "groups")]; !hasGroups || claimString(claims, cfgDefault(e, "oidc.emailClaim", "email")) == "" {
				// userinfo is only trusted when it describes the same subject as the ID token
				if ui, err := p.UserInfo(cctx, oauth2.StaticTokenSource(tok)); err == nil && ui.Subject == idt.Subject {
					extra := map[string]any{}
					if ui.Claims(&extra) == nil {
						for k, v := range extra {
							if _, ok := claims[k]; !ok {
								claims[k] = v
							}
						}
					}
				}
			}
			return OIDCLogin(e, idt.Issuer+"|"+idt.Subject, claims)
		})

	ops.Register(ops.Op{Name: "auth.oidc.settings.get", Summary: "Read the SSO configuration (admin)", Method: "GET", Path: "/auth/oidc/settings", Auth: ops.AuthAdmin, UI: "GET /admin/sso"},
		func(e *ops.Env, _ NoInput) (OIDCSettings, error) { return settingsOut(e), nil })

	ops.Register(ops.Op{Name: "auth.oidc.settings.update", Summary: "Update the SSO configuration stored in the database (admin; env vars still override)", Method: "PUT", Path: "/auth/oidc/settings", Auth: ops.AuthAdmin, UI: "POST /ui/admin/sso"},
		func(e *ops.Env, in OIDCSettingsIn) (OIDCSettings, error) {
			if in.Issuer != nil {
				trimmed := strings.TrimSpace(*in.Issuer)
				if trimmed != "" {
					u, err := url.Parse(trimmed)
					if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
						return OIDCSettings{}, ops.Invalid("issuer must be an http(s) URL")
					}
				}
				in.Issuer = &trimmed
			}
			if in.ClientSecret != nil && *in.ClientSecret == "" {
				in.ClientSecret = nil // blank keeps the stored secret
			}
			var au *AuditEntry
			err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				au = nil
				prev := map[string]string{}
				rows, err := tx.QueryContext(e.Ctx, `SELECT key,value FROM config WHERE key LIKE 'oidc.%'`)
				if err != nil {
					return err
				}
				for rows.Next() {
					var k, v string
					if err := rows.Scan(&k, &v); err != nil {
						rows.Close()
						return err
					}
					prev[k] = v
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return err
				}
				rows.Close()

				var changed []string
				changes := map[string]any{}
				set := func(k string, v *string) error {
					if v == nil {
						return nil
					}
					newVal := strings.TrimSpace(*v)
					oldVal := prev["oidc."+k]
					if oldVal == newVal {
						return nil
					}
					if _, err := tx.ExecContext(e.Ctx, `INSERT INTO config(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, "oidc."+k, newVal); err != nil {
						return err
					}
					changed = append(changed, k)
					changes[k] = map[string]any{"old": oldVal, "new": newVal}
					return nil
				}
				// clientSecret is write-only: never record old or new secret values in the audit trail.
				setSecret := func(v *string) error {
					if v == nil {
						return nil
					}
					newVal := strings.TrimSpace(*v)
					if _, err := tx.ExecContext(e.Ctx, `INSERT INTO config(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, "oidc.clientSecret", newVal); err != nil {
						return err
					}
					changed = append(changed, "clientSecret")
					if newVal == "" {
						changes["clientSecret"] = "cleared"
					} else {
						changes["clientSecret"] = "updated"
					}
					return nil
				}
				setB := func(k string, v *bool) error {
					if v == nil {
						return nil
					}
					newVal := fmt.Sprint(*v)
					oldVal := prev["oidc."+k]
					if oldVal == newVal {
						return nil
					}
					if _, err := tx.ExecContext(e.Ctx, `INSERT INTO config(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, "oidc."+k, newVal); err != nil {
						return err
					}
					changed = append(changed, k)
					changes[k] = map[string]any{"old": oldVal, "new": newVal}
					return nil
				}
				for _, err := range []error{set("issuer", in.Issuer), set("clientId", in.ClientID), setSecret(in.ClientSecret), set("scopes", in.Scopes),
					set("emailClaim", in.EmailClaim), set("nameClaim", in.NameClaim), set("usernameClaim", in.UsernameClaim), set("groupsClaim", in.GroupsClaim), set("adminGroup", in.AdminGroup), set("userGroup", in.UserGroup),
					set("workerGroup", in.WorkerGroup), set("guestGroup", in.GuestGroup), setB("requireGroup", in.RequireGroup), set("teamPrefix", in.TeamPrefix),
					setB("autoProvision", in.AutoProvision)} {
					if err != nil {
						return err
					}
				}
				if len(changed) > 0 {
					entry := AuditEntry{Action: AuditOIDCSettingsUpdate, TargetKind: "settings", TargetID: "oidc", TargetName: "OIDC settings",
						Details: map[string]any{"fields": changed, "changes": changes}, Source: auditSource(e)}
					auditActor(e.Ctx, tx, e.User, &entry)
					if err := writeAudit(e.Ctx, tx, &entry); err != nil {
						return err
					}
					au = &entry
				}
				return nil
			})
			if err != nil {
				return OIDCSettings{}, err
			}
			e.DB.InvalidateConfig()
			if au != nil {
				logAudit(*au)
			}
			provMu.Lock()
			providers = map[string]*oidc.Provider{}
			provMu.Unlock()
			return settingsOut(e), nil
		})
}
