package server_test

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	bearer := map[string]string{"Authorization": "Bearer " + e.admin}
	_, h, _ := e.rawReqH("GET", "/healthz", nil, nil)
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "same-origin",
		"Permissions-Policy":     "camera=(), microphone=(), geolocation=(), payment=()",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self';", "style-src 'self' 'unsafe-inline'", "img-src 'self' data:", "connect-src 'self'",
		"form-action 'self'", "base-uri 'none'", "object-src 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-eval") || regexp.MustCompile(`script-src[^;]*unsafe-inline`).MatchString(csp) {
		t.Errorf("CSP must not allow inline scripts or eval: %q", csp)
	}
	if h.Get("Content-Security-Policy-Report-Only") != "" {
		t.Error("enforce mode sends no report-only header")
	}
	if h.Get("Strict-Transport-Security") != "" {
		t.Error("HSTS is not enabled")
	}
	// API responses carry the headers too
	_, h, _ = e.rawReqH("GET", "/api/v1/auth/me", bearer, nil)
	if h.Get("X-Frame-Options") != "DENY" {
		t.Error("headers missing on /api")
	}
	// authenticated HTML pages: Cache-Control private (not no-store)
	_, h, body := e.rawReqH("GET", "/settings", map[string]string{"Authorization": "Bearer " + e.admin}, nil)
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("settings: %q %.80s", ct, body)
	}
	if cc := h.Get("Cache-Control"); cc != "private" {
		t.Errorf("HTML Cache-Control = %q, want private", cc)
	}
}

func TestPublicPagesReferrerPolicy(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/share/nope", "/public/nope"} {
		_, h, _ := e.rawReqH("GET", p, nil, nil)
		if got := h.Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s Referrer-Policy = %q", p, got)
		}
		if h.Get("Cache-Control") == "private" {
			t.Errorf("%s: public pages are not marked private", p)
		}
	}
}

func TestLoginRedirectEscapesNext(t *testing.T) {
	e := newEnv(t)
	code, h, _ := e.rawReqH("GET", "/settings?a=b&next=//evil.example", nil, nil)
	if code != 303 {
		t.Fatalf("anon: %d", code)
	}
	if loc := h.Get("Location"); loc != "/login?next=%2Fsettings%3Fa%3Db%26next%3D%2F%2Fevil.example" {
		t.Fatalf("Location not escaped: %s", loc)
	}
}

func TestCSRFProtection(t *testing.T) {
	e := newEnv(t)
	json := "application/json"
	post := func(hdr map[string]string) int {
		h := map[string]string{"Authorization": "Bearer " + e.admin, "Content-Type": json}
		for k, v := range hdr {
			h[k] = v
		}
		code, _ := e.rawReq("POST", "/api/v1/projects", h, strings.NewReader(`{"name":"p"}`))
		return code
	}
	if c := post(nil); c != 200 { // CLI / agents: no Origin, no Sec-Fetch-*
		t.Fatalf("bearer client without browser headers: %d", c)
	}
	if c := post(map[string]string{"X-API-Key": e.admin}); c != 200 {
		t.Fatalf("X-API-Key client: %d", c)
	}
	if c := post(map[string]string{"Sec-Fetch-Site": "cross-site"}); c != 403 {
		t.Fatalf("cross-site browser POST: %d, want 403", c)
	}
	if c := post(map[string]string{"Origin": "https://evil.example"}); c != 403 {
		t.Fatalf("foreign Origin POST: %d, want 403", c)
	}
	if c := post(map[string]string{"Sec-Fetch-Site": "same-origin"}); c != 200 {
		t.Fatalf("same-origin POST: %d", c)
	}
	// the configured WEAVE_BASE_URL origin is trusted (reverse proxies that rewrite Host)
	if c := post(map[string]string{"Origin": "http://weave.test"}); c != 200 {
		t.Fatalf("Origin == BaseURL: %d", c)
	}
	// safe methods are never blocked
	if code, _ := e.rawReq("GET", "/api/v1/auth/me", map[string]string{"Authorization": "Bearer " + e.admin, "Sec-Fetch-Site": "cross-site"}, nil); code != 200 {
		t.Fatalf("cross-site GET: %d", code)
	}
}

func TestCSPModes(t *testing.T) {
	t.Setenv("WEAVE_CSP", "report-only")
	e := newEnv(t)
	_, h, _ := e.rawReqH("GET", "/healthz", nil, nil)
	if h.Get("Content-Security-Policy") != "frame-ancestors 'none'" || !strings.Contains(h.Get("Content-Security-Policy-Report-Only"), "script-src 'self'") {
		t.Errorf("report-only: %q / %q", h.Get("Content-Security-Policy"), h.Get("Content-Security-Policy-Report-Only"))
	}
	t.Setenv("WEAVE_CSP", "off")
	e = newEnv(t)
	_, h, _ = e.rawReqH("GET", "/healthz", nil, nil)
	if h.Get("Content-Security-Policy") != "frame-ancestors 'none'" || h.Get("Content-Security-Policy-Report-Only") != "" {
		t.Errorf("off: %q", h.Get("Content-Security-Policy"))
	}
}

// Share pages without their own policy get the global one.
func TestSharePageKeepsGlobalPolicy(t *testing.T) {
	e := newEnv(t)
	_, h, _ := e.rawReqH("GET", "/share/nope", nil, nil)
	if got := h.Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self'") {
		t.Errorf("share page lost the global policy: %q", got)
	}
}

func TestStaticETagAndGzip(t *testing.T) {
	e := newEnv(t)
	cl := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	req, _ := http.NewRequest("GET", e.ts.URL+"/static/boards_board.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	gzBody, _ := io.ReadAll(res.Body)
	res.Body.Close()

	if res.StatusCode != 200 {
		t.Fatalf("GET /static/boards_board.js status = %d", res.StatusCode)
	}
	etag := res.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag header")
	}
	if cc := res.Header.Get("Cache-Control"); cc != "public, no-cache" {
		t.Errorf("Cache-Control = %q, want public, no-cache", cc)
	}
	if ce := res.Header.Get("Content-Encoding"); ce != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", ce)
	}
	if v := res.Header.Get("Vary"); !strings.Contains(v, "Accept-Encoding") {
		t.Errorf("Vary = %q, want Accept-Encoding", v)
	}
	zr, err := gzip.NewReader(strings.NewReader(string(gzBody)))
	if err != nil {
		t.Fatalf("gzip decode: %v", err)
	}
	plain, _ := io.ReadAll(zr)
	zr.Close()
	if !strings.Contains(string(plain), "board") {
		t.Errorf("unexpected static JS body length %d", len(plain))
	}

	// Conditional 304
	req304, _ := http.NewRequest("GET", e.ts.URL+"/static/boards_board.js", nil)
	req304.Header.Set("If-None-Match", etag)
	res304, err := cl.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	b304, _ := io.ReadAll(res304.Body)
	res304.Body.Close()
	if res304.StatusCode != http.StatusNotModified || len(b304) != 0 {
		t.Errorf("If-None-Match: status=%d len=%d, want 304 and empty body", res304.StatusCode, len(b304))
	}
}

func TestDynamicGzipAndBypass(t *testing.T) {
	e := newEnv(t)
	cl := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	// Dynamic JSON compresses cleanly when Accept-Encoding: gzip is sent.
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/v1/_ops", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer "+e.admin)
	res, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	gzBody, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/api/v1/_ops status=%d encoding=%q", res.StatusCode, res.Header.Get("Content-Encoding"))
	}
	if !strings.Contains(res.Header.Get("Vary"), "Accept-Encoding") {
		t.Errorf("Vary = %q, want Accept-Encoding", res.Header.Get("Vary"))
	}
	zr, err := gzip.NewReader(strings.NewReader(string(gzBody)))
	if err != nil {
		t.Fatalf("gzip decode: %v", err)
	}
	raw, _ := io.ReadAll(zr)
	zr.Close()
	if !strings.Contains(string(raw), "board.get") {
		t.Errorf("decoded JSON missing expected ops payload")
	}

	// Auth paths and Cache-Control: no-store paths must NOT be gzipped (BREACH protection).
	for _, path := range []string{"/auth/login", "/events?since=0"} {
		r, _ := http.NewRequest("GET", e.ts.URL+path, nil)
		r.Header.Set("Accept-Encoding", "gzip")
		if strings.HasPrefix(path, "/events") {
			r.Header.Set("Authorization", "Bearer "+e.admin)
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			r = r.WithContext(ctx)
			resp, derr := cl.Do(r)
			if derr == nil {
				if ce := resp.Header.Get("Content-Encoding"); ce != "" {
					t.Errorf("%s compressed as %q, must bypass gzip", path, ce)
				}
				resp.Body.Close()
			}
			cancel()
			continue
		}
		resp, derr := cl.Do(r)
		if derr != nil {
			t.Fatal(derr)
		}
		resp.Body.Close()
		if ce := resp.Header.Get("Content-Encoding"); ce != "" {
			t.Errorf("%s compressed as %q, must bypass gzip", path, ce)
		}
	}

	// Dynamic response with Cache-Control: no-store must bypass gzip.
	bd := e.newBoard("PubGzip")
	pubMeta := e.must(e.admin, "POST", "/projects/"+bd.proj+"/public", map[string]any{"isPublic": true, "publicLevel": "summary"})
	tok := pubMeta["publicToken"].(string)

	pr, _ := http.NewRequest("GET", e.ts.URL+"/public/projects/"+tok+"/boards/"+bd.id, nil)
	pr.Header.Set("Accept-Encoding", "gzip")
	pres, perr := cl.Do(pr)
	if perr != nil {
		t.Fatal(perr)
	}
	pres.Body.Close()
	if ce := pres.Header.Get("Content-Encoding"); ce != "" {
		t.Errorf("no-store public project page compressed as %q, must bypass gzip", ce)
	}
}

func TestServerShutdown(t *testing.T) {
	e := newEnv(t)
	var exited atomic.Bool
	e.srv.Go(func(ctx context.Context) {
		<-ctx.Done()
		exited.Store(true)
	})
	e.srv.Shutdown()
	if !exited.Load() {
		t.Fatal("Server.Shutdown did not cancel and wait for Go worker")
	}
}
