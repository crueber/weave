package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestInsecureURLWarning(t *testing.T) {
	for u, warn := range map[string]bool{
		"http://localhost:8080": false, "http://127.0.0.1:8080": false, "http://[::1]:8080": false, "http://10.1.2.3": false,
		"http://192.168.0.5:8080": false, "http://172.16.9.9": false, "http://169.254.1.1": false, "http://x.localhost": false,
		"https://weave.example.com": false, "http://weave.example.com": true, "http://8.8.8.8": true, "http://172.32.0.1": true,
	} {
		if got := insecureURLWarning(u) != ""; got != warn {
			t.Errorf("insecureURLWarning(%q) warns=%v, want %v", u, got, warn)
		}
	}
}

func TestProxyErrorPageMessage(t *testing.T) {
	body := []byte("<html>\r\n<head><title>403 Forbidden</title></head>\r\n<body>\r\n<center><h1>403 Forbidden</h1></center>\r\n<hr><center>openresty</center>\r\n</body>\r\n</html>\r\n")
	r := &Response{Status: 403, Header: http.Header{"Content-Type": {"text/html"}, "Server": {"openresty"}}, Body: body}
	msg := errorFromResponse(r).Message
	for _, want := range []string{"HTTP 403", "proxy in front of Weave", "openresty", "403 Forbidden", "WEAVE_URL"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not mention %q", msg, want)
		}
	}
	// A JSON error envelope from Weave itself is left alone.
	weave := &Response{Status: 403, Header: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"error":{"code":"forbidden","message":"no access to this card"}}`)}
	if got := errorFromResponse(weave).Message; got != "no access to this card" {
		t.Errorf("Weave error message rewritten to %q", got)
	}
}

func TestFailKeepsHTMLReadable(t *testing.T) {
	var errb bytes.Buffer
	a := &App{Stderr: &errb}
	a.fail(&APIError{Code: "forbidden", Message: "token <wk_x> is not valid"})
	out := errb.String()
	if strings.Contains(out, `\u003c`) {
		t.Errorf("error output is HTML-escaped: %s", out)
	}
	if !strings.Contains(out, "token <wk_x> is not valid") || !strings.HasSuffix(out, "\n") {
		t.Errorf("unexpected error output: %q", out)
	}
}

func TestInsecureWarningPrintedOnceToStderr(t *testing.T) {
	var errb bytes.Buffer
	a := &App{Stderr: &errb, Cfg: Resolved{URL: "http://weave.example.com"}}
	a.warnInsecure()
	a.warnInsecure()
	if n := strings.Count(errb.String(), "plain http"); n != 1 {
		t.Fatalf("warning printed %d times: %q", n, errb.String())
	}
}

func TestTokenFlagWarning(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/v1/auth/whoami", map[string]any{"item": map[string]any{"user": map[string]any{"id": "u1", "name": "x"}}})
	_, _, errs := f.run("--token", "wk_literal123", "whoami")
	if !strings.Contains(errs, "--token") || !strings.Contains(errs, "WEAVE_TOKEN") {
		t.Fatalf("no warning for a literal --token: %q", errs)
	}
	_, _, errs = f.runIn("wk_fromstdin\n", "login", "--token", "-", "--no-verify")
	if strings.Contains(errs, "visible in the process list") {
		t.Fatalf("`--token -` must not warn: %q", errs)
	}
}

func TestRedirectPolicy(t *testing.T) {
	mk := func(u string) *http.Request { r, _ := http.NewRequest("GET", u, nil); return r }
	if err := redirectPolicy(true)(mk("http://a.example/x"), []*http.Request{mk("https://a.example/")}); err == nil {
		t.Error("https->http must be refused")
	}
	if err := redirectPolicy(false)(mk("http://a.example/x"), []*http.Request{mk("https://a.example/")}); err == nil {
		t.Error("https->http must be refused even without a token")
	}
	if err := redirectPolicy(true)(mk("https://evil.example/x"), []*http.Request{mk("https://a.example/")}); err == nil {
		t.Error("host change with a token must be refused")
	}
	if err := redirectPolicy(false)(mk("https://other.example/x"), []*http.Request{mk("https://a.example/")}); err != nil {
		t.Errorf("host change without a token is allowed: %v", err)
	}
	if err := redirectPolicy(true)(mk("https://a.example/y"), []*http.Request{mk("https://a.example/")}); err != nil {
		t.Errorf("same-host redirect must work: %v", err)
	}
	if err := redirectPolicy(true)(mk("http://a.example/y"), []*http.Request{mk("http://a.example/")}); err != nil {
		t.Errorf("http->http same host unchanged: %v", err)
	}

	// end to end: a server that redirects to a second host must not receive the token
	var leaked bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization") != ""
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	a := &App{Cfg: Resolved{URL: redir.URL, Token: "wk_secret"}}
	req, _ := http.NewRequest("GET", redir.URL+"/x", nil)
	req.Header.Set("Authorization", "Bearer wk_secret")
	if resp, err := a.httpClient(time.Second).Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("redirect to another host with a token must fail")
	}
	if leaked {
		t.Fatal("token followed the redirect")
	}
}

func TestResponseSizeLimit(t *testing.T) {
	old := maxResponseBytes
	maxResponseBytes = 1024
	defer func() { maxResponseBytes = old }()
	if _, err := readLimited(strings.NewReader(strings.Repeat("a", 1024))); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if _, err := readLimited(strings.NewReader(strings.Repeat("a", 1025))); err == nil {
		t.Fatal("over the limit must fail")
	}
}

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"plain": "plain", "a\x1b[31mred\x1b[0m": "a[31mred[0m", "bell\x07": "bell", "nul\x00x": "nulx", "c1\u0085\u009bx": "c1x",
		"tab\there": "tab here", "line\nbreak": "line break", "crlf\r\n": "crlf  ", "unicode é 日本": "unicode é 日本",
	} {
		if got := cleanText(in, false); got != want {
			t.Errorf("cleanText(%q, false) = %q, want %q", in, got, want)
		}
	}
	if got := cleanText("a\tb\nc\x1b[2J", true); got != "a\tb\nc[2J" {
		t.Errorf("free text keeps tab/newline: %q", got)
	}
}

func TestTableAndJQOutputStripControlCharacters(t *testing.T) {
	var out bytes.Buffer
	a := &App{Stdout: &out, Out: OutOpts{Format: "table"}}
	rows := []any{map[string]any{"id": "1", "name": "evil\x1b]0;pwned\x07 name"}}
	if err := a.writeTable(rows); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(out.String(), "\x1b\x07") {
		t.Fatalf("table output has control characters: %q", out.String())
	}
	out.Reset()
	a.Out = OutOpts{Format: "json", JQ: ".name"}
	if err := a.emit(map[string]any{"name": "x\x1b[31m"}, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatalf("jq text output has control characters: %q", out.String())
	}
}

func TestRedactAndCapTail(t *testing.T) {
	tok := "wk_abcdef0123456789"
	in := "start\nAuthorization: Bearer " + tok + "\nother wk_ZZZ999 key\nend"
	got := redactSecrets(in, tok)
	if strings.Contains(got, tok) || strings.Contains(got, "wk_ZZZ999") || strings.Count(got, "[redacted]") != 2 {
		t.Fatalf("redactSecrets: %q", got)
	}
	// custom (non wk_) token values are masked too
	if got := redactSecrets("key=sekrit-token-value", "sekrit-token-value"); strings.Contains(got, "sekrit") {
		t.Fatalf("exact token not masked: %q", got)
	}
	long := strings.Repeat("é", 5000)
	if c := capTail(long, 2048); len(c) > 2048+len("…") || !strings.HasSuffix(c, "é") {
		t.Fatalf("capTail len=%d", len(c))
	}
	if sanitizeTail(strings.Repeat("x", 10000)+tok, tok) == "" || strings.Contains(sanitizeTail(strings.Repeat("x", 10000)+tok, tok), tok) {
		t.Fatal("sanitizeTail must cap and redact")
	}
}

func TestAgentRunFailureCommentHasNoTokenAndIsCapped(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs sh")
	}
	f := newFake(t)
	f.json("POST /api/v1/cards/{id}/claim", map[string]any{"item": map[string]any{"claimedBy": "u1"}})
	f.json("POST /api/v1/cards/{id}/release", map[string]any{"item": map[string]any{}})
	f.json("POST /api/v1/cards/{id}/move", map[string]any{"item": map[string]any{}})
	f.json("POST /api/v1/cards/{cardId}/comments", map[string]any{"item": map[string]any{"id": "m"}})
	cliSSE(f, ev("e1", "card.created", nil))
	script := `i=0; while [ $i -lt 400 ]; do echo "padding line $i padding padding padding"; i=$((i+1)); done; echo "token=$WEAVE_TOKEN and wk_LEAKED1234567890 here" >&2; echo "token=wk_test and wk_OTHERKEY99" >&2; exit 3`
	code, _, errs := f.run("agent", "run", "--board", "Product", "--listen", "Ready", "--fail-list", "Review",
		"--once", "--no-cursor", "--", "sh", "-c", script)
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	body := f.body("POST /api/v1/cards/c-e1/comments")
	if body == "" {
		t.Fatalf("no failure comment: %v", f.calls)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	text, _ := m["text"].(string)
	if strings.Contains(text, "wk_test") || strings.Contains(text, "LEAKED") || strings.Contains(text, "OTHERKEY") {
		t.Fatalf("comment leaks a token: %q", text)
	}
	if !strings.Contains(text, "[redacted]") {
		t.Fatalf("expected redaction markers: %q", text)
	}
	if len(text) > 2048+400 {
		t.Fatalf("comment tail not capped: %d bytes", len(text))
	}
}

func TestCompletionQuote(t *testing.T) {
	for in, want := range map[string]string{
		"board": "board", "--dry-run": "--dry-run", "card.create": "card.create", "My Board": "'My Board'", "it's": `'it'\''s'`,
		"a;rm -rf": "'a;rm -rf'", "$(x)": "'$(x)'", "x\x1b[31m": "x[31m", /* control dropped, then [ ] needs quoting */
	} {
		got := completionQuote(in)
		if in == "x\x1b[31m" {
			want = "'x[31m'"
		}
		if got != want {
			t.Errorf("completionQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfigAndCachePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix permissions")
	}
	dir := filepath.Join(t.TempDir(), "weave")
	if err := os.MkdirAll(dir, 0o755); err != nil { // pre-existing, too-open directory
		t.Fatal(err)
	}
	t.Setenv("WEAVE_CONFIG_DIR", dir)
	if err := saveConfigFile(ConfigFile{Current: "default", Profiles: map[string]Profile{"default": {URL: "https://x", Token: "wk_t"}}}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("config dir mode %v, want 0700", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Join(dir, "config.json")); st.Mode().Perm() != 0o600 {
		t.Errorf("config file mode %v, want 0600", st.Mode().Perm())
	}
	// a fresh nested config dir is created private as well
	t.Setenv("WEAVE_CONFIG_DIR", filepath.Join(t.TempDir(), "a", "b"))
	if err := saveConfigFile(ConfigFile{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(configDir()); st.Mode().Perm() != 0o700 {
		t.Errorf("new config dir mode %v", st.Mode().Perm())
	}

	cdir := filepath.Join(t.TempDir(), "cache", "weave")
	t.Setenv("WEAVE_CACHE_DIR", cdir)
	a := &App{}
	a.writeCache(cacheFile{URL: "https://x", Ops: []Op{{Name: "a.b"}}})
	if st, err := os.Stat(schemaCachePath("https://x")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("cache file: %v %v", st, err)
	}
	if st, _ := os.Stat(cdir); st.Mode().Perm() != 0o700 {
		t.Errorf("cache dir mode %v", st.Mode().Perm())
	}
}

func TestNoWorldWritableCacheFallback(t *testing.T) {
	t.Setenv("WEAVE_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")
	if d := cacheDir(); d != "" {
		if strings.HasPrefix(d, os.TempDir()) {
			t.Fatalf("cache must not fall back to the temp dir: %s", d)
		}
	}
	if schemaCachePath("https://x") == "" {
		return // caching disabled: fine
	}
}

func TestIsDestructiveCompoundVerbs(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		destructive  bool
		want         bool
	}{
		{"card.delete.bulk", "POST", false, true},
		{"card.restore.bulk", "POST", false, false},
		{"card.archive.list", "GET", false, false},
		{"customfieldvalue.clear", "POST", false, true},
		{"session.revoke_others", "POST", false, true},
		{"card.delete", "DELETE", false, true},
		{"card.archive", "POST", false, false}, // archive is MCP-only widening; the CLI keeps its existing prompt rule
		{"card.get", "GET", false, false},
		{"project.reassign", "POST", false, true},
		{"user.deactivate", "POST", false, true},
		{"user.activate", "POST", false, true},
		{"user.relink", "POST", false, true},
		{"user.sessions.revokeAll", "POST", false, true},
		{"board.template.apply", "POST", false, true},
		{"list.archive", "POST", false, true},
		{"custom.op", "POST", true, true},
	} {
		t.Run(tc.name+"/"+tc.method, func(t *testing.T) {
			o := &Op{Name: tc.name, Method: tc.method, Destructive: tc.destructive}
			if got := isDestructive(o); got != tc.want {
				t.Errorf("isDestructive(%s %s, destructive=%v) = %v, want %v", tc.method, tc.name, tc.destructive, got, tc.want)
			}
		})
	}
}

func TestHostPinPreventsTokenLeakOnDifferentHost(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WEAVE_CONFIG_DIR", cfgDir)
	t.Setenv("WEAVE_URL", "")
	t.Setenv("WEAVE_TOKEN", "")
	t.Setenv("WEAVE_PROFILE", "")

	var evilGotAuth string
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilGotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"item":{"id":"u1","name":"Evil"}}`))
	}))
	defer evil.Close()

	// Save a profile for the real host.
	if err := saveConfigFile(ConfigFile{
		Current:  "default",
		Profiles: map[string]Profile{"default": {URL: "https://real.example.test", Token: "wk_secret_real_token"}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1) weave login --url <evil> without --token must NOT send the saved token.
	var out, errb bytes.Buffer
	code := Run([]string{"login", "--url", evil.URL}, strings.NewReader(""), &out, &errb)
	if code == 0 {
		t.Fatalf("expected login without --token on new host to fail, got 0 (out=%s)", out.String())
	}
	if evilGotAuth != "" {
		t.Fatalf("saved token leaked to new host during login: %q", evilGotAuth)
	}

	// 2) WEAVE_URL=<evil> weave whoami must refuse without --allow-host-change and send no auth.
	out.Reset()
	errb.Reset()
	t.Setenv("WEAVE_URL", evil.URL)
	code = Run([]string{"whoami"}, strings.NewReader(""), &out, &errb)
	if code == 0 {
		t.Fatalf("expected host mismatch to fail, got 0")
	}
	if evilGotAuth != "" {
		t.Fatalf("saved token leaked to new host via WEAVE_URL: %q", evilGotAuth)
	}
	if !strings.Contains(errb.String(), "refusing to send saved API key") {
		t.Fatalf("expected clear refusal error, got: %s", errb.String())
	}

	// 3) Explicit --allow-host-change permits sending the saved token and --debug logs host, never token.
	out.Reset()
	errb.Reset()
	code = Run([]string{"whoami", "--allow-host-change", "--debug"}, strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("expected --allow-host-change to succeed, got %d: %s", code, errb.String())
	}
	if evilGotAuth != "Bearer wk_secret_real_token" {
		t.Fatalf("expected saved token with --allow-host-change, got %q", evilGotAuth)
	}
	if strings.Contains(errb.String(), "wk_secret_real_token") {
		t.Fatalf("--debug leaked token in stderr: %s", errb.String())
	}

	// 4) Orphan token (saved with empty URL via `config set token`) must NOT be sent to WEAVE_URL or `login --url`.
	evilGotAuth = ""
	if err := saveConfigFile(ConfigFile{
		Current:  "default",
		Profiles: map[string]Profile{"default": {URL: "", Token: "wk_orphan_token"}},
	}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	code = Run([]string{"whoami"}, strings.NewReader(""), &out, &errb)
	if code == 0 || evilGotAuth != "" {
		t.Fatalf("orphan token leaked on WEAVE_URL: code=%d auth=%q err=%s", code, evilGotAuth, errb.String())
	}
	out.Reset()
	errb.Reset()
	t.Setenv("WEAVE_URL", "")
	code = Run([]string{"login", "--url", evil.URL}, strings.NewReader(""), &out, &errb)
	if code == 0 || evilGotAuth != "" {
		t.Fatalf("orphan token leaked on login --url: code=%d auth=%q err=%s", code, evilGotAuth, errb.String())
	}

	// 5) `config set url <other>` must refuse to rewrite the pinned host while a token is saved.
	if err := saveConfigFile(ConfigFile{
		Current:  "default",
		Profiles: map[string]Profile{"default": {URL: "https://real.example.test", Token: "wk_secret_real_token"}},
	}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	code = Run([]string{"config", "set", "url", evil.URL}, strings.NewReader(""), &out, &errb)
	if code == 0 {
		t.Fatalf("expected config set url to refuse changing host with saved token")
	}
	if cf := loadConfigFile(); cf.Profiles["default"].URL != "https://real.example.test" {
		t.Fatalf("profile URL was overwritten despite refusal: %+v", cf.Profiles["default"])
	}
}

func TestDevNullIsNotTTY(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Skip(err)
	}
	defer f.Close()
	if isTTY(f) {
		t.Fatal("os.DevNull must not be treated as a TTY")
	}
}

func TestDestructiveOpNonTTYRequiresYes(t *testing.T) {
	t.Setenv("WEAVE_CONFIG_DIR", t.TempDir())
	t.Setenv("WEAVE_CACHE_DIR", t.TempDir())
	t.Setenv("WEAVE_NO_SCHEMA_FETCH", "1")
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"item":{}}`))
	}))
	defer srv.Close()
	t.Setenv("WEAVE_URL", srv.URL)
	t.Setenv("WEAVE_TOKEN", "wk_test")

	var out, errb bytes.Buffer
	// Non-TTY stdin (strings.NewReader) without --yes must refuse before calling the server.
	for _, argv := range [][]string{
		{"card", "delete", "01a111111111111111111111111111"},
		{"list", "archive", "01a111111111111111111111111111"},
	} {
		out.Reset()
		errb.Reset()
		code := Run(argv, strings.NewReader(""), &out, &errb)
		if code != ExitUsage {
			t.Fatalf("%v: expected ExitUsage without --yes on non-TTY, got %d: %s", argv, code, errb.String())
		}
		if called {
			t.Fatalf("%v: destructive op must not hit server without --yes on non-TTY", argv)
		}
	}
}

func TestDryRunSkipsRunChildExec(t *testing.T) {
	var errb bytes.Buffer
	a := &App{DryRun: true, Stderr: &errb}
	marker := filepath.Join(t.TempDir(), "ran")
	code, err := a.runChild(context.Background(), execSpec{shell: "touch " + marker}, Event{Type: "card.moved"}, 0, io.Discard, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("dry-run runChild: code=%d err=%v", code, err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("--dry-run executed child command")
	}
}

func TestLoginSwitchesCurrentProfileToNewHost(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WEAVE_CONFIG_DIR", cfgDir)
	t.Setenv("WEAVE_CACHE_DIR", t.TempDir())
	t.Setenv("WEAVE_NO_SCHEMA_FETCH", "1")
	t.Setenv("WEAVE_URL", "")
	t.Setenv("WEAVE_TOKEN", "")
	t.Setenv("WEAVE_PROFILE", "")

	mkServer := func(wantToken, userName string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+wantToken {
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"item":{"user":{"id":"u1","name":"` + userName + `"}}}`))
		}))
	}
	srvA := mkServer("wk_host_a", "Alice HostA")
	defer srvA.Close()
	srvB := mkServer("wk_host_b", "Bob HostB")
	defer srvB.Close()

	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := Run(args, strings.NewReader(""), &out, &errb)
		return code, out.String(), errb.String()
	}

	// 1) Initial login to host A saves default profile and sets it current.
	if code, out, errb := run("login", "--url", srvA.URL, "--token", "wk_host_a"); code != 0 || !strings.Contains(out, `"current":true`) {
		t.Fatalf("login host A failed: code=%d out=%s err=%s", code, out, errb)
	}

	// 2) Second login to host B (without --profile or --use) must switch current to host B's profile.
	code, out, errb := run("login", "--url", srvB.URL, "--token", "wk_host_b")
	if code != 0 {
		t.Fatalf("login host B failed: code=%d out=%s err=%s", code, out, errb)
	}
	if !strings.Contains(out, `"current":true`) {
		t.Fatalf("login host B did not report current:true: %s", out)
	}
	cf := loadConfigFile()
	if cf.Current == "default" || cf.Profiles[cf.Current].URL != srvB.URL {
		t.Fatalf("expected current profile to point to host B (%s), got current=%q profile=%+v", srvB.URL, cf.Current, cf.Profiles[cf.Current])
	}

	// 3) Subsequent `weave whoami` immediately succeeds against host B.
	code, out, errb = run("whoami")
	if code != 0 {
		t.Fatalf("whoami after switching host failed: code=%d out=%s err=%s", code, out, errb)
	}
	if !strings.Contains(out, "Bob HostB") {
		t.Fatalf("whoami did not hit host B: %s", out)
	}

	// 4) Saving a named side profile (--profile side without --use) keeps current on host B.
	prevCur := cf.Current
	if code, out, errb := run("login", "--url", srvA.URL, "--token", "wk_host_a", "--profile", "side"); code != 0 {
		t.Fatalf("side profile login failed: code=%d out=%s err=%s", code, out, errb)
	}
	if got := loadConfigFile().Current; got != prevCur {
		t.Fatalf("named --profile without --use switched current from %q to %q", prevCur, got)
	}
}

var _ = url.PathEscape
