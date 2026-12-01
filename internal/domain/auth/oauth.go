package auth

// OAuth 2.1 authorization server for the MCP resource (docs/DESIGN.md "MCP endpoint"). Weave holds no
// password: authorize sends people through the existing OIDC sign-in (or reuses their browser session) and
// asks for consent. Authorization codes, access tokens and refresh tokens are stored only as SHA-256.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

const (
	ScopeRead  = "mcp:read"
	ScopeWrite = "mcp:write"
	ScopeAdmin = "mcp:admin"

	tokPrefixAccess  = "wat_"
	tokPrefixRefresh = "wrt_"
	tokPrefixCode    = "wco_"

	codeTTL = 60 * time.Second
)

func oauthEnvInt(k string, def int64) int64 {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

func accessTTL() time.Duration {
	return time.Duration(max(1, oauthEnvInt("WEAVE_OAUTH_ACCESS_MINUTES", 60))) * time.Minute
}
func refreshTTL() time.Duration {
	return time.Duration(max(1, oauthEnvInt("WEAVE_OAUTH_REFRESH_DAYS", 30))) * 24 * time.Hour
}
func unusedClientTTL() time.Duration {
	return time.Duration(max(1, oauthEnvInt("WEAVE_OAUTH_CLIENT_TTL_HOURS", 24))) * time.Hour
}
func maxClients() int64 { return oauthEnvInt("WEAVE_OAUTH_MAX_CLIENTS", 5000) }

// oauthEnabled: WEAVE_MCP_OAUTH=0|false|off switches the OAuth server off (API keys keep working).
func oauthEnabled(e *ops.Env) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WEAVE_MCP_OAUTH"))) {
	case "0", "false", "off", "no":
		return false
	}
	return oauthBase(e) != ""
}

func oauthBase(e *ops.Env) string { return strings.TrimRight(cfgOf(e).BaseURL, "/") }
func oauthResource(e *ops.Env) string {
	if b := oauthBase(e); b != "" {
		return b + "/mcp"
	}
	return ""
}

// sameResource compares an RFC 8707 resource indicator with ours (a trailing slash is not a difference).
func sameResource(got, want string) bool {
	return want != "" && strings.TrimRight(got, "/") == strings.TrimRight(want, "/")
}

func newSecret(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func hashEq(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func oauthAudit(kind string, kv ...any) {
	var sb strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		fmt.Fprintf(&sb, " %v=%v", kv[i], kv[i+1])
	}
	log.Printf("mcp: AUDIT oauth.%s%s", kind, sb.String())
}

// ---- redirect URIs, PKCE, scopes ----

func isLoopbackHost(h string) bool { return h == "127.0.0.1" || h == "::1" || h == "localhost" }

// validRedirectURI: https, or http on a loopback host (native clients); no fragment, no userinfo.
func validRedirectURI(s string) (*url.URL, bool) {
	if s == "" || len(s) > 512 || strings.ContainsAny(s, "#\\") {
		return nil, false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return nil, false
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return nil, false
	}
	// The host reaches a CSP header (consent page) and the consent screen: ASCII letters, digits, dots and hyphens
	// (a punycode name is ASCII, so a homograph is always shown in its xn-- form), or an IP literal; numeric port only.
	if h := u.Hostname(); !hostRe.MatchString(h) && net.ParseIP(h) == nil {
		return nil, false
	}
	if pt := u.Port(); pt != "" && !portRe.MatchString(pt) {
		return nil, false
	}
	switch u.Scheme {
	case "https":
		return u, true
	case "http":
		return u, isLoopbackHost(u.Hostname())
	}
	return nil, false
}

// redirectMatches: exact string match; a registered loopback http URI also matches any port (RFC 8252 7.3).
func redirectMatches(registered, requested string) bool {
	if registered == requested {
		return true
	}
	r, ok := validRedirectURI(registered)
	q, ok2 := validRedirectURI(requested)
	if !ok || !ok2 || r.Scheme != "http" || q.Scheme != "http" {
		return false
	}
	return r.Hostname() == q.Hostname() && r.Path == q.Path && r.RawQuery == q.RawQuery
}

var (
	hostRe      = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)
	portRe      = regexp.MustCompile(`^[0-9]{1,5}$`)
	challengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	verifierRe  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

func pkceOK(verifier, challenge string) bool {
	if !verifierRe.MatchString(verifier) {
		return false
	}
	h := sha256.Sum256([]byte(verifier))
	return hashEq(base64.RawURLEncoding.EncodeToString(h[:]), challenge)
}

func validScope(s string) bool { return s == ScopeRead || s == ScopeWrite || s == ScopeAdmin }

// parseScopes: space separated; unknown scopes are an error (offline_access/openid are ignored). Empty = default read+write.
func parseScopes(raw string) ([]string, bool) {
	seen := map[string]bool{}
	for _, s := range strings.Fields(raw) {
		switch {
		case s == "offline_access" || s == "openid":
		case validScope(s):
			seen[s] = true
		default:
			return nil, false
		}
	}
	if len(seen) == 0 {
		return []string{ScopeRead, ScopeWrite}, true
	}
	seen[ScopeRead] = true
	var out []string
	for _, s := range []string{ScopeRead, ScopeWrite, ScopeAdmin} {
		if seen[s] {
			out = append(out, s)
		}
	}
	return out, true
}

func hasScope(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ---- store ----

func nowStr() string { return db.Now() }

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func expired(s string) bool {
	t, err := time.Parse(time.RFC3339, s)
	return err != nil || !time.Now().UTC().Before(t)
}

var lastPrune atomic.Int64

// pruneOAuth removes what can no longer be used: dead codes and tokens, long-revoked or expired grants and
// registrations that were never used (a client that never reached consent) or that went idle without a grant.
func pruneOAuth(e *ops.Env, force bool) {
	now := time.Now()
	if last := lastPrune.Load(); !force && (now.Unix()-last < 600 || !lastPrune.CompareAndSwap(last, now.Unix())) {
		return
	}
	lastPrune.Store(now.Unix())
	n := ts(now)
	ctx := e.Ctx
	_, _ = e.DB.ExecContext(ctx, `DELETE FROM oauth_codes WHERE expires_at<?`, ts(now.Add(-time.Hour)))
	_, _ = e.DB.ExecContext(ctx, `DELETE FROM oauth_grants WHERE expires_at<? OR (revoked_at IS NOT NULL AND revoked_at<?)`, n, ts(now.Add(-30*24*time.Hour)))
	_, _ = e.DB.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE expires_at<?`, n)
	_, _ = e.DB.ExecContext(ctx, `DELETE FROM oauth_clients WHERE last_used_at IS NULL AND created_at<?`, ts(now.Add(-unusedClientTTL())))
	_, _ = e.DB.ExecContext(ctx, `DELETE FROM oauth_clients WHERE last_used_at<? AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id=oauth_clients.id)`, ts(now.Add(-90*24*time.Hour)))
}

type oauthClient struct {
	ID, Name string
	URIs     []string
	Used     bool
}

func loadClient(e *ops.Env, id string) (*oauthClient, bool) {
	var c oauthClient
	var raw string
	var used sql.NullString
	if len(id) > 128 || id == "" {
		return nil, false
	}
	if err := e.DB.QueryRowContext(e.Ctx, `SELECT id,name,redirect_uris,last_used_at FROM oauth_clients WHERE id=?`, id).Scan(&c.ID, &c.Name, &raw, &used); err != nil {
		return nil, false
	}
	c.Used = used.Valid
	if err := json.Unmarshal([]byte(raw), &c.URIs); err != nil {
		return nil, false
	}
	return &c, true
}

func (c *oauthClient) allows(uri string) bool {
	for _, r := range c.URIs {
		if redirectMatches(r, uri) {
			return true
		}
	}
	return false
}

func userPrincipal(e *ops.Env, id string) (*ops.Principal, bool) {
	var p ops.Principal
	err := e.DB.QueryRowContext(e.Ctx, `SELECT id,role,name,is_agent FROM users WHERE id=? AND is_deactivated=0 AND deleted_at IS NULL AND is_agent=0`, id).Scan(&p.UserID, &p.Role, &p.Name, &p.IsAgent)
	if err != nil {
		return nil, false
	}
	return &p, true
}

// revokeGrantTx revokes a grant and deletes its tokens (the refresh family).
func revokeGrantTx(tx *sql.Tx, ctx context.Context, grantID, when string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, when, grantID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM oauth_tokens WHERE grant_id=?`, grantID)
	return err
}

// issueTokensTx mints an access and a refresh token for a grant and slides the grant's expiry.
func issueTokensTx(tx *sql.Tx, ctx context.Context, grantID string) (access, refresh string, err error) {
	access, refresh = newSecret(tokPrefixAccess), newSecret(tokPrefixRefresh)
	now := time.Now().UTC()
	if _, err = tx.ExecContext(ctx, `INSERT INTO oauth_tokens(id,grant_id,kind,token_hash,created_at,expires_at) VALUES(?,?,?,?,?,?)`,
		db.NewID(), grantID, "access", sha(access), ts(now), ts(now.Add(accessTTL()))); err != nil {
		return
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO oauth_tokens(id,grant_id,kind,token_hash,created_at,expires_at) VALUES(?,?,?,?,?,?)`,
		db.NewID(), grantID, "refresh", sha(refresh), ts(now), ts(now.Add(refreshTTL()))); err != nil {
		return
	}
	_, err = tx.ExecContext(ctx, `UPDATE oauth_grants SET expires_at=? WHERE id=?`, ts(now.Add(refreshTTL())), grantID)
	return
}

// verifyAccessToken resolves an access token for the resource; it is the OAuth credential of /mcp.
func verifyAccessToken(e *ops.Env, token, resource string) (*ops.OAuthToken, string) {
	const bad = "invalid, expired or revoked access token"
	if !strings.HasPrefix(token, tokPrefixAccess) || len(token) > 200 {
		return nil, bad
	}
	h := sha(token)
	var tokHash, texp, gid, scopes, res, gexp, cname string
	var grev, glast sql.NullString
	var p ops.Principal
	err := e.DB.QueryRowContext(e.Ctx, `SELECT t.token_hash,t.expires_at,g.id,g.scopes,g.resource,g.revoked_at,g.expires_at,g.last_used_at,c.name,u.id,u.role,u.name,u.is_agent
		FROM oauth_tokens t JOIN oauth_grants g ON g.id=t.grant_id JOIN oauth_clients c ON c.id=g.client_id JOIN users u ON u.id=g.user_id
		WHERE t.token_hash=? AND t.kind='access' AND u.is_deactivated=0 AND u.deleted_at IS NULL AND u.is_agent=0`, h).
		Scan(&tokHash, &texp, &gid, &scopes, &res, &grev, &gexp, &glast, &cname, &p.UserID, &p.Role, &p.Name, &p.IsAgent)
	if err != nil || !hashEq(tokHash, h) || grev.Valid || expired(texp) || expired(gexp) {
		return nil, bad
	}
	if !sameResource(res, resource) {
		return nil, "access token was issued for a different resource"
	}
	sc := strings.Fields(scopes)
	if p.Role != "admin" {
		keep := sc[:0:0]
		for _, s := range sc {
			if s != ScopeAdmin {
				keep = append(keep, s)
			}
		}
		sc = keep
	}
	if !hasScope(sc, ScopeAdmin) {
		// Ordinary ops decide admin-only behaviour by role inside the handler: without mcp:admin the token acts as a
		// plain member, whoever consented.
		p.Role = "boardUser"
	}
	if !glast.Valid || func() bool {
		t, err := time.Parse(time.RFC3339, glast.String)
		return err != nil || time.Since(t) > time.Minute
	}() {
		_, _ = e.DB.ExecContext(e.Ctx, `UPDATE oauth_grants SET last_used_at=? WHERE id=?`, nowStr(), gid)
	}
	return &ops.OAuthToken{Principal: p, Scopes: sc, GrantID: gid, ClientName: cname}, ""
}

func init() { ops.OAuthVerify = verifyAccessToken }
