package main

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/crueber/weave/internal/desktop"
)

func TestBackgroundFor_FollowsThemeAndSystemDarkMode(t *testing.T) {
	dark := func() bool { return true }
	light := func() bool { return false }

	tests := []struct {
		theme string
		sys   func() bool
		want  application.RGBA
	}{
		{"dark", light, darkBackground},
		{"light", dark, lightBackground},
		{"system", dark, darkBackground},
		{"system", light, lightBackground},
		{"system", nil, lightBackground},
		{"", nil, lightBackground},
	}
	for _, tc := range tests {
		if got := backgroundFor(tc.theme, tc.sys); got != tc.want {
			t.Errorf("backgroundFor(%q) = %+v, want %+v", tc.theme, got, tc.want)
		}
	}
}

func TestWindowOptions_RestoresValidStateAndFallsBack(t *testing.T) {
	bg := backgroundFor("light", nil)
	def := windowOptions("http://127.0.0.1:45678/", nil, bg, false)
	if def.Title != "Weave" || def.URL != "http://127.0.0.1:45678/" {
		t.Fatalf("unexpected title/url: %+v", def)
	}
	if def.Width != defaultWidth || def.Height != defaultHeight || def.MinWidth != minWidth || def.MinHeight != minHeight {
		t.Errorf("default size = %dx%d (min %dx%d)", def.Width, def.Height, def.MinWidth, def.MinHeight)
	}

	saved := &windowState{X: 40, Y: 60, W: 1280, H: 800, Maximised: true}
	got := windowOptions("http://127.0.0.1:45678/", saved, bg, true)
	if got.Width != 1280 || got.Height != 800 || got.X != 40 || got.Y != 60 || got.StartState != application.WindowStateMaximised || !got.DevToolsEnabled {
		t.Errorf("restored options = %+v", got)
	}

	for name, bad := range map[string]*windowState{
		"too small":    {W: 300, H: 200},
		"absurd":       {W: 90000, H: 800},
		"off in space": {X: 99999, Y: 0, W: 1280, H: 800},
	} {
		o := windowOptions("http://127.0.0.1:45678/", bad, bg, false)
		if o.Width != defaultWidth || o.Height != defaultHeight {
			t.Errorf("%s: got %dx%d, want default %dx%d", name, o.Width, o.Height, defaultWidth, defaultHeight)
		}
	}
}

func TestSaveAndLoadWindowState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "window.json")
	want := windowState{X: 120, Y: 80, W: 1300, H: 820, Maximised: false}
	if err := saveWindowState(path, want); err != nil {
		t.Fatalf("saveWindowState: %v", err)
	}
	got := loadWindowState(path)
	if got == nil || *got != want {
		t.Fatalf("loadWindowState = %+v, want %+v", got, want)
	}
}

func TestConfigureMenu_AddsCheckForUpdatesAndKeepsZoom(t *testing.T) {
	m := application.NewMenu()
	m.AddRole(application.FileMenu)
	m.AddRole(application.EditMenu)
	m.AddRole(application.ViewMenu)
	m.AddRole(application.WindowMenu)
	m.AddRole(application.HelpMenu)

	clicked := false
	configureMenu(m, func() { clicked = true })

	if m.FindByLabel("Learn More") != nil {
		t.Error("expected default Wails 'Learn More' item to be removed")
	}
	if item := m.FindByLabel(checkUpdatesLabel); item == nil {
		t.Fatal("expected Check for Updates item in menu")
	}
	for _, r := range []application.Role{application.ZoomIn, application.ZoomOut, application.ResetZoom} {
		if m.FindByRole(r) == nil {
			t.Errorf("expected zoom role %v to remain in View menu", r)
		}
	}
	_ = clicked
}

func TestParseExternalURL(t *testing.T) {
	appURL := "http://127.0.0.1:45678"
	tests := []struct {
		raw  string
		want bool
	}{
		{"https://github.com/crueber/weave", true},
		{"http://example.com/docs", true},
		{"mailto:user@example.com", true},
		{"http://127.0.0.1:45678/projects", false},
		{"http://127.0.0.1:9999/other", false},
		{"http://[::1]:45678/x", false},
		{"javascript:alert(1)", false},
		{"file:///etc/passwd", false},
		{"https://example.com/\nfoo", false},
	}
	for _, tc := range tests {
		_, got := parseExternalURL(tc.raw, appURL)
		if got != tc.want {
			t.Errorf("parseExternalURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestIsAllowedBridgeOrigin(t *testing.T) {
	appURL := "http://127.0.0.1:45678"
	if !isAllowedBridgeOrigin(&application.OriginInfo{Origin: "http://127.0.0.1:45678", IsMainFrame: true}, appURL) {
		t.Error("expected matching main frame origin to be allowed")
	}
	if isAllowedBridgeOrigin(&application.OriginInfo{Origin: "http://127.0.0.1:45678", IsMainFrame: false}, appURL) {
		t.Error("expected child frame origin to be rejected")
	}
	if isAllowedBridgeOrigin(&application.OriginInfo{Origin: "https://evil.example", IsMainFrame: true}, appURL) {
		t.Error("expected foreign origin to be rejected")
	}
}

func TestDesktopStartServesHomePage(t *testing.T) {
	t.Setenv("WEAVE_DESKTOP_PORT", "")
	ctx := context.Background()
	inst, err := desktop.Start(ctx, desktop.Options{
		DataDir: t.TempDir(),
		Version: "dev",
	})
	if err != nil {
		t.Fatalf("desktop.Start: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = inst.Shutdown(shutCtx)
	})

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}

	resp, err := client.Get(inst.URL() + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(bodyBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, body = %s", resp.StatusCode, body)
	}
	if resp.Request.URL.Path != "/" {
		t.Fatalf("final URL path = %q, want /", resp.Request.URL.Path)
	}
	if !strings.Contains(body, "Projects") {
		t.Fatalf("GET / body missing Projects heading: %s", body)
	}

	setResp, err := client.Get(inst.URL() + "/settings?section=updates")
	if err != nil {
		t.Fatalf("GET /settings?section=updates: %v", err)
	}
	setResp.Body.Close()
	if setResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /settings?section=updates status = %d, want 200", setResp.StatusCode)
	}

	panelResp, err := client.Get(inst.URL() + "/ui/desktop/update/panel")
	if err != nil {
		t.Fatalf("GET /ui/desktop/update/panel: %v", err)
	}
	panelResp.Body.Close()
	if panelResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ui/desktop/update/panel status = %d, want 200", panelResp.StatusCode)
	}
}
