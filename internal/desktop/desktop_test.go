package desktop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/localidp"
	"github.com/crueber/weave/internal/ops"

	_ "github.com/crueber/weave/internal/all"
)

func TestAcquirePortPersistsAndFailsWhenHeld(t *testing.T) {
	t.Setenv("WEAVE_DESKTOP_PORT", "")
	dir := t.TempDir()

	ln1, port1, err := AcquirePort(dir)
	if err != nil {
		t.Fatalf("first AcquirePort: %v", err)
	}
	if port1 < MinPort || port1 > MaxPort {
		_ = ln1.Close()
		t.Fatalf("port %d outside [%d, %d]", port1, MinPort, MaxPort)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "desktop.port"))
	if err != nil {
		_ = ln1.Close()
		t.Fatalf("read desktop.port: %v", err)
	}
	if strings.TrimSpace(string(raw)) != strconv.Itoa(port1) {
		_ = ln1.Close()
		t.Fatalf("desktop.port = %q, want %d", string(raw), port1)
	}

	// While listener 1 holds the saved port, AcquirePort must fail rather than drift.
	if lnHeld, pHeld, err := AcquirePort(dir); err == nil {
		_ = lnHeld.Close()
		_ = ln1.Close()
		t.Fatalf("expected error while port %d is held, got port %d", port1, pHeld)
	}
	_ = ln1.Close()

	// Once released, AcquirePort reuses the exact persisted port.
	ln2, port2, err := AcquirePort(dir)
	if err != nil {
		t.Fatalf("second AcquirePort: %v", err)
	}
	defer ln2.Close()
	if port2 != port1 {
		t.Fatalf("reused port = %d, want %d", port2, port1)
	}
}

func TestAcquirePortEnvOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WEAVE_DESKTOP_PORT", "123")
	if ln, _, err := AcquirePort(dir); err == nil {
		_ = ln.Close()
		t.Fatal("expected invalid WEAVE_DESKTOP_PORT error")
	}

	// Pick a free port via net.Listen, release it, and bind via WEAVE_DESKTOP_PORT.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wantPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	t.Setenv("WEAVE_DESKTOP_PORT", strconv.Itoa(wantPort))
	ln, gotPort, err := AcquirePort(dir)
	if err != nil {
		t.Fatalf("AcquirePort env override: %v", err)
	}
	defer ln.Close()
	if gotPort != wantPort {
		t.Fatalf("got port %d, want %d", gotPort, wantPort)
	}
}

func TestDesktopStartAuthAndRestart(t *testing.T) {
	t.Setenv("WEAVE_DESKTOP_PORT", "")
	dir := t.TempDir()

	// Write a stale lock to verify dead-PID cleanup works.
	if err := os.WriteFile(filepath.Join(dir, "desktop.lock"), []byte("99999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	inst1, err := Start(context.Background(), Options{DataDir: dir})
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = inst1.Shutdown(ctx)
	})

	port1 := inst1.Port()
	idpAddr1 := inst1.IDPAddr()
	if port1 < MinPort || port1 > MaxPort {
		t.Fatalf("port %d outside [%d, %d]", port1, MinPort, MaxPort)
	}

	// Second Start on the same running dataDir must report ErrAlreadyRunning.
	if instDup, err := Start(context.Background(), Options{DataDir: dir}); err == nil {
		_ = instDup.Shutdown(context.Background())
		t.Fatal("expected ErrAlreadyRunning on second Start")
	} else {
		var running *ErrAlreadyRunning
		if !errors.As(err, &running) || running.URL != inst1.URL() {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	// Full browser login flow starting at GET /.
	jar1, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client1 := &http.Client{Jar: jar1, Timeout: 10 * time.Second}
	resp, err := client1.Get(inst1.URL() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, body = %s", resp.StatusCode, string(body))
	}
	if resp.Request.URL.Path != "/" {
		t.Fatalf("final URL path = %q, want /", resp.Request.URL.Path)
	}

	// Verify session cookie was issued.
	u, _ := http.NewRequest("GET", inst1.URL()+"/", nil)
	var hasSession bool
	for _, ck := range jar1.Cookies(u.URL) {
		if ck.Name == "weave_session" && ck.Value != "" {
			hasSession = true
		}
	}
	if !hasSession {
		t.Fatalf("missing weave_session cookie: %+v", jar1.Cookies(u.URL))
	}

	// Verify desktop settings section ("updates") is exposed in nav.
	setResp, err := client1.Get(inst1.URL() + "/settings?section=updates")
	if err != nil {
		t.Fatalf("GET /settings: %v", err)
	}
	setBody, _ := io.ReadAll(setResp.Body)
	setResp.Body.Close()
	if setResp.StatusCode != http.StatusOK || !strings.Contains(string(setBody), "?section=updates") {
		t.Fatalf("expected desktop Updates section in settings: status=%d", setResp.StatusCode)
	}
	panelResp, err := client1.Get(inst1.URL() + "/ui/desktop/update/panel")
	if err != nil {
		t.Fatalf("GET /ui/desktop/update/panel: %v", err)
	}
	panelBody, _ := io.ReadAll(panelResp.Body)
	panelResp.Body.Close()
	if panelResp.StatusCode != http.StatusOK || !strings.Contains(string(panelBody), "Dev build") {
		t.Fatalf("expected Dev build Updates panel, got status=%d body=%s", panelResp.StatusCode, string(panelBody))
	}

	// Verify OIDC overrides are surfaced as read-only (fromEnv) on settings endpoint.
	oidcResp, err := client1.Get(inst1.URL() + "/api/v1/auth/oidc/settings")
	if err != nil {
		t.Fatalf("GET /api/v1/auth/oidc/settings: %v", err)
	}
	var oidcSettings struct {
		Item struct {
			Issuer   string   `json:"issuer"`
			ClientID string   `json:"clientId"`
			FromEnv  []string `json:"fromEnv"`
		} `json:"item"`
	}
	_ = json.NewDecoder(oidcResp.Body).Decode(&oidcSettings)
	oidcResp.Body.Close()
	if oidcResp.StatusCode != http.StatusOK || oidcSettings.Item.Issuer != localidp.LogicalIssuer || oidcSettings.Item.ClientID != "weave-desktop" {
		t.Fatalf("unexpected oidc settings: status=%d %+v", oidcResp.StatusCode, oidcSettings.Item)
	}
	for _, wantKey := range []string{"issuer", "clientId", "clientSecret", "scopes", "autoProvision"} {
		found := false
		for _, k := range oidcSettings.Item.FromEnv {
			if k == wantKey {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected %q in fromEnv %v", wantKey, oidcSettings.Item.FromEnv)
		}
	}

	// Shut down first instance before inspecting DB and restarting.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := inst1.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown 1: %v", err)
	}

	// Verify provisioned user and that config table has zero oidc.* rows.
	d, err := db.Open(filepath.Join(dir, "weave.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	var userID, name, role string
	var oidcSub sql.NullString
	err = d.QueryRow(`SELECT id, name, role, oidc_sub FROM users WHERE is_agent=0 AND deleted_at IS NULL`).
		Scan(&userID, &name, &role, &oidcSub)
	if err != nil {
		_ = d.Close()
		t.Fatalf("query user: %v", err)
	}
	wantUser := localidp.CurrentOSUser()
	if name != wantUser.Name {
		_ = d.Close()
		t.Fatalf("user name = %q, want %q", name, wantUser.Name)
	}
	if role != "admin" || !authz.SystemAdmin(&ops.Env{User: &ops.Principal{UserID: userID, Role: role}}) {
		_ = d.Close()
		t.Fatalf("expected SystemAdmin role, got %q", role)
	}
	wantSub := localidp.LogicalIssuer + "|local-owner"
	if !oidcSub.Valid || oidcSub.String != wantSub {
		_ = d.Close()
		t.Fatalf("oidc_sub = %q, want %q", oidcSub.String, wantSub)
	}

	var oidcRows int
	if err := d.QueryRow(`SELECT COUNT(*) FROM config WHERE key LIKE 'oidc.%'`).Scan(&oidcRows); err != nil {
		_ = d.Close()
		t.Fatal(err)
	}
	if oidcRows != 0 {
		_ = d.Close()
		t.Fatalf("config table has %d oidc.* rows, want 0", oidcRows)
	}
	_ = d.Close()

	// Restart on the same dataDir: same 5-digit app port, fresh ephemeral IdP port,
	// and a fresh browser session must sign in cleanly without deniedRebind.
	inst2, err := Start(context.Background(), Options{DataDir: dir})
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = inst2.Shutdown(ctx)
	})

	if inst2.Port() != port1 {
		t.Fatalf("restarted port = %d, want %d", inst2.Port(), port1)
	}
	if inst2.IDPAddr() == idpAddr1 {
		t.Fatalf("expected a fresh ephemeral IdP port on restart, still got %s", inst2.IDPAddr())
	}

	jar2, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client2 := &http.Client{Jar: jar2, Timeout: 10 * time.Second}
	resp2, err := client2.Get(inst2.URL() + "/")
	if err != nil {
		t.Fatalf("GET / after restart: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || resp2.Request.URL.Path != "/" {
		t.Fatalf("re-login after restart failed: status=%d path=%q body=%s", resp2.StatusCode, resp2.Request.URL.Path, string(body2))
	}

	var hasSession2 bool
	for _, ck := range jar2.Cookies(u.URL) {
		if ck.Name == "weave_session" && ck.Value != "" {
			hasSession2 = true
		}
	}
	if !hasSession2 {
		t.Fatalf("missing weave_session cookie after restart")
	}
}
