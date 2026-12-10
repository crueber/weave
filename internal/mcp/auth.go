package mcp

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/crueber/weave/internal/ops"
)

// Granted scopes. An API key carries all of them (its owner's role and memberships are the limit);
// OAuth tokens (a later slice) will carry what the person consented to.
const (
	ScopeRead  = "mcp:read"
	ScopeWrite = "mcp:write"
	ScopeAdmin = "mcp:admin"
)

// allScopes returns a fresh slice per request (callers never share or mutate a global).
func allScopes() []string { return []string{ScopeRead, ScopeWrite, ScopeAdmin} }

// Auth is an authenticated /mcp caller.
type Auth struct {
	P       ops.Principal
	Scopes  []string
	Via     string // credential type: apikey | oauth
	Token   string // the presented credential, kept only to redact it from output
	Aud     string // OAuth: the audience the token was issued for (always <base>/mcp)
	GrantID string // OAuth: the grant (refresh family) behind the token
	req     *http.Request
	recheck func(ctx context.Context) bool
}

// revalidate re-checks the presented credential (long-running calls): an API key must still exist and its owner be
// active; an OAuth token must be unexpired, unrevoked, of a live grant, for this audience, and its user active.
func (a *Auth) revalidate(ctx context.Context) bool { return a.recheck == nil || a.recheck(ctx) }

type ctxKey struct{}

func (a *Auth) has(scope string) bool {
	for _, s := range a.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// permits reports whether the granted scopes allow running o at all (read ops need mcp:read,
// anything that is not a GET needs mcp:write, system administration needs mcp:admin). The op's own
// authorization still runs afterwards: a scope only ever narrows.
// oauthDenied: ops that mint or manage credentials are never reachable with an OAuth token (an app that was only
// allowed to act as you must not be able to turn that into a permanent key or edit its own grant).
func oauthDenied(name string) bool {
	switch name {
	case "apikey.generate", "apikey.revoke", "apikey.list", "agent.create", "agent.rotateKey", "session.list", "session.revoke", "session.revoke_others", "user.sessions.revokeAll":
		return true
	}
	return strings.HasPrefix(name, "oauth.")
}

func (a *Auth) permits(o *ops.Op) bool {
	if a.Via == "oauth" && oauthDenied(o.Name) {
		return false
	}
	switch {
	case o.Auth == ops.AuthAdmin:
		return a.has(ScopeAdmin) && (o.Method == http.MethodGet || a.has(ScopeWrite))
	case o.Method != http.MethodGet:
		return a.has(ScopeWrite)
	}
	return a.has(ScopeRead)
}

// visible hides ops this credential cannot use from listings (admin ops from non-admins).
func (a *Auth) visible(o *ops.Op) bool {
	if o.Auth == ops.AuthAdmin && (a.P.Role != "admin" || a.P.IsAgent) {
		return false
	}
	return a.permits(o)
}

// authenticateMCP is the one credential seam of the endpoint: it returns the principal and the
// scopes granted to the presented credential, or nil and a reason. Session cookies are never
// consulted (a browser must not be able to drive /mcp with ambient credentials), and a bearer
// that is not an API key is refused. A second credential type (OAuth access tokens) plugs in
// here as another branch that returns its own scopes.
func (s *Server) authenticateMCP(r *http.Request) (*Auth, string) {
	tok := ""
	if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
		tok = k
	} else if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		tok = strings.TrimSpace(h[7:])
	}
	if tok == "" {
		return nil, "authentication required: sign in through OAuth, or send an API key as Authorization: Bearer wk_..."
	}
	if strings.HasPrefix(tok, "wat_") && s.oauthOn() {
		return s.authenticateOAuth(r, tok)
	}
	if !strings.HasPrefix(tok, "wk_") {
		return nil, "unrecognised credential: use an OAuth access token or an API key (wk_...)"
	}
	// authenticate on a copy that carries only the key: no cookie can take part
	r2 := r.Clone(r.Context())
	r2.Header = http.Header{"X-Api-Key": {tok}}
	e := &ops.Env{Ctx: r.Context(), DB: s.d.DB, Hub: s.d.Hub, Svc: s.d.Svc, Req: r2}
	p := ops.Authenticate(e, r2)
	if p == nil {
		if e.AuthMsg != "" {
			return nil, e.AuthMsg
		}
		return nil, "invalid or revoked API key"
	}
	uid := p.UserID
	a := &Auth{P: *p, Scopes: allScopes(), Via: "apikey", Token: tok, req: r2}
	a.recheck = func(ctx context.Context) bool {
		e := &ops.Env{Ctx: ctx, DB: s.d.DB, Hub: s.d.Hub, Svc: s.d.Svc, Req: r2}
		p := ops.Authenticate(e, r2)
		return p != nil && p.UserID == uid
	}
	return a, ""
}

// authenticateOAuth resolves an OAuth access token issued by this server for this resource.
func (s *Server) authenticateOAuth(r *http.Request, tok string) (*Auth, string) {
	if ops.OAuthVerify == nil {
		return nil, "OAuth is not available"
	}
	aud := s.baseURL() + "/mcp"
	e := &ops.Env{Ctx: r.Context(), DB: s.d.DB, Hub: s.d.Hub, Svc: s.d.Svc}
	t, why := ops.OAuthVerify(e, tok, aud)
	if t == nil {
		return nil, why
	}
	r2 := r.Clone(r.Context())
	r2.Header = http.Header{} // nothing ambient: no cookie, no key
	a := &Auth{P: t.Principal, Scopes: append([]string(nil), t.Scopes...), Via: "oauth", Token: tok, Aud: aud, GrantID: t.GrantID, req: r2}
	if a.Aud != s.baseURL()+"/mcp" { // defence in depth; OAuthVerify already bound the audience
		return nil, "access token was issued for a different resource"
	}
	a.recheck = func(ctx context.Context) bool {
		e := &ops.Env{Ctx: ctx, DB: s.d.DB, Hub: s.d.Hub, Svc: s.d.Svc}
		t2, _ := ops.OAuthVerify(e, tok, aud)
		return t2 != nil && t2.GrantID == a.GrantID && t2.Principal.UserID == a.P.UserID
	}
	return a, ""
}

// oauthOn: the OAuth server is mounted unless WEAVE_MCP_OAUTH is switched off (and it needs a base URL).
func (s *Server) oauthOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WEAVE_MCP_OAUTH"))) {
	case "0", "false", "off", "no":
		return false
	}
	return s.baseURL() != "" && ops.OAuthVerify != nil
}

// ---- rate limiting ----

// limiter is a per-principal token bucket for tool calls (sustained rate per second; burst 10x,
// at least 20). rate 0 turns it off.
type limiter struct {
	rate  float64
	burst float64
	mu    sync.Mutex
	m     map[string]*bkt
	prune time.Time
	now   func() time.Time
}

type bkt struct {
	tokens float64
	last   time.Time
}

func newLimiter(rate float64) *limiter {
	b := rate * 10
	if b < 20 {
		b = 20
	}
	return &limiter{rate: rate, burst: b, m: map[string]*bkt{}, now: time.Now}
}

const maxLimiterKeys = 100000

// take reports whether the caller may proceed and, when not, how long to wait.
func (l *limiter) take(key string) (bool, time.Duration) {
	if l.rate <= 0 {
		return true, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.prune) > time.Minute {
		l.prune = now
		for k, b := range l.m {
			if now.Sub(b.last) > 10*time.Minute {
				delete(l.m, k)
			}
		}
	}
	b := l.m[key]
	if b == nil {
		if len(l.m) >= maxLimiterKeys {
			for k := range l.m {
				delete(l.m, k)
				break
			}
		}
		b = &bkt{tokens: l.burst, last: now}
		l.m[key] = b
	}
	if dt := now.Sub(b.last).Seconds(); dt > 0 {
		b.tokens = min(l.burst, b.tokens+dt*l.rate)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// slots caps concurrent long-polls per principal.
type slots struct {
	max int
	mu  sync.Mutex
	m   map[string]int
}

func newSlots(max int) *slots { return &slots{max: max, m: map[string]int{}} }

func (s *slots) acquire(key string) (func(), bool) {
	if s.max <= 0 {
		return func() {}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[key] >= s.max {
		return nil, false
	}
	s.m[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.m[key]--; s.m[key] <= 0 {
				delete(s.m, key)
			}
		})
	}, true
}
