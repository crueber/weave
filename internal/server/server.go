// Package server mounts REST (/api/v1), SSE (/events), static files and the HTMX UI.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/events"
	"github.com/crueber/weave/internal/mcp"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
	"github.com/crueber/weave/internal/web"
)

type Server struct {
	Cfg config.Config
	DB  *db.DB
	Hub *realtime.Hub
	Svc map[string]any // shared services; domain init hooks may add (see Hooks)

	limOnce    sync.Once
	limits     *limits
	pubOnce    sync.Once
	pubStreams *publicProjectRegistry

	ctxMu        sync.Mutex
	baseCtx      context.Context
	cancel       context.CancelFunc
	bgWG         sync.WaitGroup
	shutdownOnce sync.Once
}

// SetBaseContext attaches a parent context whose cancellation stops server-owned
// background workers during Shutdown. Call before running server.Hooks.
func (s *Server) SetBaseContext(ctx context.Context) {
	if ctx == nil {
		return
	}
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.baseCtx, s.cancel = context.WithCancel(ctx)
}

// Context returns the server's lifecycle context, creating one on demand.
func (s *Server) Context() context.Context {
	s.ctxMu.Lock()
	defer s.ctxMu.Unlock()
	if s.baseCtx == nil {
		s.baseCtx, s.cancel = context.WithCancel(context.Background())
	}
	return s.baseCtx
}

// Go runs fn as a tracked background worker receiving the server lifecycle context.
func (s *Server) Go(fn func(context.Context)) {
	ctx := s.Context()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		fn(ctx)
	}()
}

// Shutdown cancels the server lifecycle context, stops public-project stream
// broadcasters, and waits for all server-tracked background workers to exit.
func (s *Server) Shutdown() {
	s.shutdownOnce.Do(func() {
		s.ctxMu.Lock()
		cancel := s.cancel
		s.ctxMu.Unlock()
		if cancel != nil {
			cancel()
		}
		if s.pubStreams != nil {
			s.pubStreams.Shutdown()
		}
		s.bgWG.Wait()
	})
}

// Hooks run at startup after the Server is built (seed admin, start workers…).
var Hooks []func(*Server) error

// legacyRecheck is how often an open `rooms=` stream re-authenticates its caller (tests shorten it).
var legacyRecheck = 30 * time.Second

func (s *Server) env(r *http.Request) *ops.Env {
	e := &ops.Env{Ctx: r.Context(), DB: s.DB, Hub: s.Hub, Svc: s.Svc, Req: r}
	if ops.Authenticate != nil {
		e.User = ops.Authenticate(e, r)
	}
	return e
}

func (s *Server) Handler() (http.Handler, error) {
	mux := http.NewServeMux()
	allOps := ops.All()
	schemas := make([]ops.Schema, 0, len(allOps))
	for _, o := range allOps {
		o := o
		schemas = append(schemas, o.Schema())
		mux.HandleFunc(o.Method+" /api/v1"+o.Path, func(w http.ResponseWriter, r *http.Request) { s.serveOp(o, w, r) })
	}
	opsJSON, err := json.Marshal(map[string]any{"items": schemas})
	if err != nil {
		return nil, err
	}
	opsJSON = append(opsJSON, '\n')
	mux.HandleFunc("GET /api/v1/_ops", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(opsJSON)
	})
	mux.HandleFunc("GET /events", s.sse)
	mux.HandleFunc("GET /public/projects/{token}/events", func(w http.ResponseWriter, r *http.Request) { s.ssePublicProject(w, r, false) })
	mux.HandleFunc("GET /p/{slug}/events", func(w http.ResponseWriter, r *http.Request) { s.ssePublicProject(w, r, true) })
	mux.Handle("GET /static/", http.StripPrefix("/static/", newStaticHandler(web.Static())))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	// the remote MCP endpoint: its own credential check (API keys; never session cookies) and Origin policy
	mcp.New(mcp.Deps{DB: s.DB, Hub: s.Hub, Svc: s.Svc, BaseURL: s.Cfg.BaseURL, Limit: s.mcpLimit}).Mount(mux)
	web.Mount(mux, s.env)
	return withHSTS(s.Cfg.BaseURL, securityHeaders(cspModeFromEnv(), s.throttle(s.csrf(gzipMiddleware(mux))))), nil
}

// csrf rejects cross-origin state-changing browser requests (Sec-Fetch-Site / Origin checks).
// Requests without those headers (CLI, curl, agents using Bearer/X-API-Key) pass untouched.
func (s *Server) csrf(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	if u, err := url.Parse(s.Cfg.BaseURL); err == nil && u.Scheme != "" && u.Host != "" {
		if err := cop.AddTrustedOrigin(u.Scheme + "://" + u.Host); err != nil {
			fmt.Println("csrf: ignoring WEAVE_BASE_URL as trusted origin:", err)
		}
	}
	// The OAuth machine endpoints carry no cookies and authenticate by their own parameters (PKCE, client id, token),
	// so browser-based MCP clients on other origins may call them; the authorize/consent form stays protected.
	for _, p := range []string{"/oauth/token", "/oauth/register", "/oauth/revoke"} {
		cop.AddInsecureBypassPattern(p)
	}
	return cop.Handler(next)
}

// pagePolicy is the Content-Security-Policy of the UI. Scripts only run from /static (no inline
// scripts, handlers, javascript: URLs or eval); inline style attributes stay allowed (dynamic
// colours are hex-validated and JS sets styles through the CSSOM). Downloads, exports and share
// pages send their own stricter policy, which replaces this one.
const pagePolicy = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
	"media-src 'self'; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'"

// cspModeFromEnv reads WEAVE_CSP: enforce (default) | report-only | off (escape hatch).
func cspModeFromEnv() string {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("WEAVE_CSP"))); v {
	case "report-only", "off":
		return v
	case "", "enforce":
	default:
		fmt.Println("WEAVE_CSP: unknown value", v, "- using enforce")
	}
	return "enforce"
}

// securityHeaders adds conservative response headers. Handlers may override any of them.
func securityHeaders(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		switch csp {
		case "report-only":
			h.Set("Content-Security-Policy", "frame-ancestors 'none'")
			h.Set("Content-Security-Policy-Report-Only", pagePolicy)
		case "off":
			h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		default:
			h.Set("Content-Security-Policy", pagePolicy)
		}
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		public := strings.HasPrefix(r.URL.Path, "/share/") || strings.HasPrefix(r.URL.Path, "/public/") || strings.HasPrefix(r.URL.Path, "/p/") || strings.HasPrefix(r.URL.Path, "/submit/")
		if public {
			h.Set("Referrer-Policy", "no-referrer")
			if strings.HasPrefix(r.URL.Path, "/public/projects/") || strings.HasPrefix(r.URL.Path, "/p/") || strings.HasPrefix(r.URL.Path, "/submit/") {
				h.Set("X-Robots-Tag", "noindex, nofollow")
			}
		} else {
			h.Set("Referrer-Policy", "same-origin")
		}
		next.ServeHTTP(&headerWriter{ResponseWriter: w, private: !public && !strings.HasPrefix(r.URL.Path, "/static/")}, r)
	})
}

// headerWriter adds "Cache-Control: private" to HTML pages that did not choose their own caching.
type headerWriter struct {
	http.ResponseWriter
	private, wrote bool
}

func (w *headerWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		h := w.Header()
		if w.private && h.Get("Cache-Control") == "" && strings.HasPrefix(h.Get("Content-Type"), "text/html") {
			h.Set("Cache-Control", "private")
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *headerWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", http.DetectContentType(b))
		}
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *headerWriter) Flush() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *headerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) serveOp(o *ops.Op, w http.ResponseWriter, r *http.Request) {
	e := s.env(r)
	// authenticate/authorize before touching the body so anonymous callers cannot make us buffer it
	err := o.Authorize(e)
	var in any
	if err == nil {
		in, err = o.Bind(r)
		if err == nil {
			defer ops.Cleanup(in)
		}
	}
	if err == nil {
		var out any
		if out, err = o.Handler(e, in); err == nil {
			if st, ok := out.(*ops.Stream); ok {
				if st.Reader != nil {
					defer st.Reader.Close()
				}
				if w.Header().Get("Cache-Control") == "" {
					cc := st.CacheControl
					if cc == "" {
						cc = "no-store"
					}
					w.Header().Set("Cache-Control", cc)
				}
				if st.ETag != "" {
					w.Header().Set("ETag", st.ETag)
					if (r.Method == http.MethodGet || r.Method == http.MethodHead) && etagMatches(r.Header.Get("If-None-Match"), st.ETag) {
						w.WriteHeader(http.StatusNotModified)
						return
					}
				}
				w.Header().Set("Content-Type", st.ContentType)
				cd := mime.FormatMediaType("attachment", map[string]string{"filename": st.Name})
				if cd == "" {
					cd = "attachment"
				}
				w.Header().Set("Content-Disposition", cd)
				if st.Reader != nil {
					_, _ = io.Copy(w, st.Reader)
				} else {
					_, _ = w.Write(st.Data)
				}
				return
			}
			resp := map[string]any{"item": out}
			if rv := reflect.ValueOf(out); rv.Kind() == reflect.Slice {
				resp["items"] = out // documented shape for lists; "item" kept for existing clients
			}
			writeJSON(w, 200, resp)
			return
		}
	}
	apiErr(w, err)
}

func apiErr(w http.ResponseWriter, err error) {
	st, code, msg := 500, "internal", "internal error"
	var e *ops.Error
	if errors.As(err, &e) {
		st, code, msg = e.Status, e.Code, e.Msg
		if e.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
		}
	} else {
		fmt.Println("api error:", err)
	}
	writeJSON(w, st, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func writeJSON(w http.ResponseWriter, st int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(st)
	_ = json.NewEncoder(w).Encode(v)
}

// etagMatches reports whether an If-None-Match header value matches etag (RFC 9110 weak comparison).
func etagMatches(inm, etag string) bool {
	if inm == "" || etag == "" {
		return false
	}
	norm := func(s string) string {
		return strings.TrimPrefix(strings.TrimSpace(s), "W/")
	}
	want := norm(etag)
	for _, part := range strings.Split(inm, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || norm(p) == want {
			return true
		}
	}
	return false
}

// reauth re-validates an open stream's credentials without touching session activity.
func (s *Server) reauth(r *http.Request, userID string) bool {
	if ops.Authenticate == nil {
		return false
	}
	p := ops.Authenticate(&ops.Env{Ctx: r.Context(), DB: s.DB, Hub: s.Hub, Svc: s.Svc, Req: r}, r)
	return p != nil && p.UserID == userID
}

// sse streams realtime events. ?rooms=board:ID,project:ID ("user:<me>" is implicit).
func (s *Server) sse(w http.ResponseWriter, r *http.Request) {
	e := s.env(r)
	if e.User == nil {
		apiErr(w, ops.Unauthorized())
		return
	}
	release, ok := s.lim().acquireStream(e.User.UserID)
	if !ok {
		tooManyStreams(w, s.lim().maxStreams)
		return
	}
	defer release()
	if envelopeMode(r) {
		s.sseEvents(w, r, e)
		return
	}
	want := map[string]bool{"user:" + e.User.UserID: true}
	for _, rm := range strings.Split(r.URL.Query().Get("rooms"), ",") {
		if rm != "" && authz.RoomAllowed(e, rm) {
			want[rm] = true
		}
	}
	rooms := make([]string, 0, len(want))
	for rm := range want {
		rooms = append(rooms, rm)
	}
	ch, cancel := s.Hub.SubscribeRooms(rooms...)
	defer cancel()
	fl, ok := w.(http.Flusher)
	if !ok {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	if _, err := fmt.Fprint(w, ": ok\n\n"); err != nil {
		return
	}
	fl.Flush()
	// a comment every 25s: a half-open connection (sleeping laptop, changed Wi-Fi) fails the write,
	// so the stream ends and its per-user slot is released
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	// Every signed-in tab holds one of these streams, so credentials are re-checked while it is
	// open: signing out, idle auto-logout (the stream itself never counts as activity, see
	// auth.isBackground), deactivation or a rotated key end it instead of delivering to a dead session.
	ac := &accessCache{e: e, ttl: 10 * time.Second, m: map[string]accessEntry{}}
	recheck := time.NewTicker(legacyRecheck)
	defer recheck.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-recheck.C:
			if !s.reauth(r, e.User.UserID) {
				return
			}
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			payload := string(b)
			if strings.HasPrefix(ev.Room, "board:") {
				bid := strings.TrimPrefix(ev.Room, "board:")
				if !ac.can(bid) {
					continue
				}
				if !ac.isMember(bid) {
					if s.isPublicHiddenDraftEvent(r.Context(), events.Row{}, payload) {
						continue
					}
					payload = s.redactPublicSSEBatch(r.Context(), []string{payload})[0]
				}
			}
			// event name enables htmx sse extension triggers (sse:<name>)
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Name, payload); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// mcpLimit puts an op run through /mcp into the same rate class the REST route of that op has
// (search, heavy), keyed by user; the endpoint cannot be classified by its own path.
func (s *Server) mcpLimit(userID, method, path string) (bool, time.Duration) {
	l := s.lim()
	r := &http.Request{Method: method, URL: &url.URL{Path: "/api/v1" + path}}
	switch classify(r) {
	case classSearch:
		if l.search.perMinute > 0 {
			return l.take("search:mcp:"+userID, l.search.perMinute/60, l.search.burst)
		}
	case classHeavy:
		if l.heavy.perMinute > 0 {
			return l.take("heavy:mcp:"+userID, l.heavy.perMinute/60, l.heavy.burst)
		}
	}
	return true, 0
}
