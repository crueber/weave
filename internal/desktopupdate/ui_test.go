package desktopupdate_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/crueber/weave/internal/all"
	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/desktopupdate"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/server"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

type fakeService struct {
	mu        sync.Mutex
	supported bool
	status    desktopupdate.Status
	checkErr  error
	checkN    int
	installN  int
	dismissed []string
	toggled   []bool
}

func (f *fakeService) Supported() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supported
}

func (f *fakeService) StatusSnapshot() desktopupdate.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeService) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status.Enabled
}

func (f *fakeService) SetEnabled(_ context.Context, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status.Enabled = on
	f.toggled = append(f.toggled, on)
	return nil
}

func (f *fakeService) Check(_ context.Context, _ desktopupdate.Trigger) (desktopupdate.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checkN++
	f.status.LastCheckedAt = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC).UnixMilli()
	if f.checkErr != nil {
		f.status.LastError = "Couldn't reach the release server."
		return f.status, f.checkErr
	}
	f.status.LastError = ""
	return f.status, nil
}

func (f *fakeService) Install(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installN++
	f.status.Phase = desktopupdate.PhaseRestarting
	return nil
}

func (f *fakeService) Dismiss(version string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dismissed = append(f.dismissed, version)
	f.status.DismissedVersion = version
	return nil
}

func mountTestHandler(t *testing.T, user *ops.Principal, desktop bool, svc desktopupdate.Service) http.Handler {
	t.Helper()
	e := testutil.Env(t, user)
	e.Svc["config"] = config.Config{DesktopMode: desktop, BaseURL: "http://localhost:8080"}
	if svc != nil {
		e.Svc["updater"] = svc
	}
	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env {
		c := *e
		c.Req = r
		return &c
	})
	return mux
}

func doReq(h http.Handler, method, path string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestDesktopUpdateUI_AccessControlAndNonDesktop404(t *testing.T) {
	admin := &ops.Principal{UserID: "u-admin", Role: "admin", Name: "Admin"}
	member := &ops.Principal{UserID: "u-member", Role: "boardUser", Name: "Member"}
	agentAdmin := &ops.Principal{UserID: "u-agent", Role: "admin", Name: "Bot", IsAgent: true}
	svc := &fakeService{supported: true, status: desktopupdate.Status{CurrentVersion: "v1.0.0", Enabled: true, Phase: desktopupdate.PhaseIdle}}

	routes := []struct{ method, path string }{
		{"GET", "/ui/desktop/update/banner"},
		{"GET", "/ui/desktop/update/panel"},
		{"POST", "/ui/desktop/update/check"},
		{"POST", "/ui/desktop/update/toggle"},
		{"POST", "/ui/desktop/update/install"},
		{"POST", "/ui/desktop/update/dismiss"},
	}

	// Non-desktop mode: 404 even for admin
	hNonDesktop := mountTestHandler(t, admin, false, svc)
	for _, rt := range routes {
		if w := doReq(hNonDesktop, rt.method, rt.path, nil, nil); w.Code != http.StatusNotFound {
			t.Errorf("non-desktop %s %s -> %d, want 404", rt.method, rt.path, w.Code)
		}
	}

	// Desktop mode, nil updater: 404
	hNilSvc := mountTestHandler(t, admin, true, nil)
	for _, rt := range routes {
		if w := doReq(hNilSvc, rt.method, rt.path, nil, nil); w.Code != http.StatusNotFound {
			t.Errorf("nil updater %s %s -> %d, want 404", rt.method, rt.path, w.Code)
		}
	}

	// Desktop mode, non-admin human & agent admin: 404
	for _, who := range []*ops.Principal{member, agentAdmin} {
		h := mountTestHandler(t, who, true, svc)
		for _, rt := range routes {
			if w := doReq(h, rt.method, rt.path, nil, nil); w.Code != http.StatusNotFound {
				t.Errorf("%s %s %s -> %d, want 404", who.Name, rt.method, rt.path, w.Code)
			}
		}
	}

	// Anonymous: 303 redirect to login
	hAnon := mountTestHandler(t, nil, true, svc)
	for _, rt := range routes {
		if w := doReq(hAnon, rt.method, rt.path, nil, nil); w.Code != http.StatusSeeOther {
			t.Errorf("anon %s %s -> %d, want 303", rt.method, rt.path, w.Code)
		}
	}
}

func TestDesktopUpdateUI_BannerAndDismissAndPolling(t *testing.T) {
	admin := &ops.Principal{UserID: "u-admin", Role: "admin", Name: "Admin"}
	svc := &fakeService{
		supported: true,
		status: desktopupdate.Status{
			Channel:        desktopupdate.ChannelGitHub,
			CurrentVersion: "v1.0.0",
			Enabled:        true,
			Phase:          desktopupdate.PhaseIdle,
			Available: &desktopupdate.Available{
				Version:    "v1.2.0",
				PageURL:    "https://github.com/crueber/weave/releases/tag/v1.2.0",
				CanInstall: true,
			},
		},
	}
	h := mountTestHandler(t, admin, true, svc)

	// Banner shows available update + Update & restart + Dismiss, and NO polling while idle
	w := doReq(h, "GET", "/ui/desktop/update/banner", nil, nil)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "Weave v1.2.0 is available") ||
		!strings.Contains(body, `hx-post="/ui/desktop/update/install"`) ||
		!strings.Contains(body, `hx-post="/ui/desktop/update/dismiss"`) {
		t.Fatalf("banner %d: %s", w.Code, body)
	}
	if strings.Contains(body, `every 2s`) {
		t.Fatalf("idle banner must not poll: %s", body)
	}

	// Non-installable (e.g. .deb) renders external Download link instead of Update & restart button
	svc.mu.Lock()
	svc.status.Available.CanInstall = false
	svc.mu.Unlock()
	w = doReq(h, "GET", "/ui/desktop/update/banner", nil, nil)
	body = w.Body.String()
	if !strings.Contains(body, `target="_blank" rel="noopener"`) || !strings.Contains(body, "Download") || strings.Contains(body, "Update &amp; restart") {
		t.Fatalf("non-installable banner: %s", body)
	}

	// Polling appears ONLY while checking|downloading|verifying|installing
	for _, ph := range []desktopupdate.Phase{desktopupdate.PhaseChecking, desktopupdate.PhaseDownloading, desktopupdate.PhaseVerifying, desktopupdate.PhaseInstalling} {
		svc.mu.Lock()
		svc.status.Phase = ph
		svc.status.Progress = 42
		svc.mu.Unlock()
		w = doReq(h, "GET", "/ui/desktop/update/banner", nil, nil)
		if !strings.Contains(w.Body.String(), `hx-trigger="every 2s"`) {
			t.Errorf("phase %s: expected polling attribute, got %s", ph, w.Body.String())
		}
	}

	// Dismiss hides the banner, while Settings > Updates panel still shows the available update
	svc.mu.Lock()
	svc.status.Phase = desktopupdate.PhaseIdle
	svc.status.Available.CanInstall = true
	svc.mu.Unlock()
	w = doReq(h, "POST", "/ui/desktop/update/dismiss", url.Values{"version": {"v1.2.0"}}, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `id="desktop-update-banner" hidden`) {
		t.Fatalf("dismiss banner %d: %s", w.Code, w.Body.String())
	}
	wPanel := doReq(h, "GET", "/ui/desktop/update/panel", nil, nil)
	if wPanel.Code != 200 || !strings.Contains(wPanel.Body.String(), "Weave v1.2.0 is available") || !strings.Contains(wPanel.Body.String(), "Update &amp; restart") {
		t.Fatalf("panel after dismiss %d: %s", wPanel.Code, wPanel.Body.String())
	}

	// Install from banner
	w = doReq(h, "POST", "/ui/desktop/update/install", nil, nil)
	if w.Code != 200 || svc.installN != 1 || !strings.Contains(w.Body.String(), "Restarting") {
		t.Fatalf("install %d (n=%d): %s", w.Code, svc.installN, w.Body.String())
	}
}

func TestDesktopUpdateUI_PanelCheckToggleAndDevBuild(t *testing.T) {
	admin := &ops.Principal{UserID: "u-admin", Role: "admin", Name: "Admin"}
	svc := &fakeService{
		supported: true,
		status: desktopupdate.Status{
			Channel:        desktopupdate.ChannelForgejo,
			CurrentVersion: "v1.0.0",
			Enabled:        true,
			Phase:          desktopupdate.PhaseIdle,
		},
	}
	h := mountTestHandler(t, admin, true, svc)

	// Initial panel: Last checked = Never
	w := doReq(h, "GET", "/ui/desktop/update/panel", nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Never") || !strings.Contains(w.Body.String(), "v1.0.0") {
		t.Fatalf("panel %d: %s", w.Code, w.Body.String())
	}

	// Toggle off (simulating bs_toggle unchecked submitting hidden enabled=false)
	w = doReq(h, "POST", "/ui/desktop/update/toggle", url.Values{"enabled": {"false"}}, nil)
	if w.Code != 200 || svc.Enabled() || !strings.Contains(w.Body.String(), "Saved") {
		t.Fatalf("toggle off %d (enabled=%v): %s", w.Code, svc.Enabled(), w.Body.String())
	}

	// Toggle on (simulating bs_toggle checked submitting checkbox true then hidden false)
	w = doReq(h, "POST", "/ui/desktop/update/toggle", url.Values{"enabled": {"true", "false"}}, nil)
	if w.Code != 200 || !svc.Enabled() {
		t.Fatalf("toggle on %d (enabled=%v): %s", w.Code, svc.Enabled(), w.Body.String())
	}

	// Check for updates (success, up to date)
	w = doReq(h, "POST", "/ui/desktop/update/check", nil, nil)
	if w.Code != 200 || svc.checkN != 1 || !strings.Contains(w.Body.String(), "Weave is up to date.") {
		t.Fatalf("check %d (n=%d): %s", w.Code, svc.checkN, w.Body.String())
	}

	// Check error shows in .auth-error
	svc.mu.Lock()
	svc.checkErr = errors.New("offline")
	svc.mu.Unlock()
	w = doReq(h, "POST", "/ui/desktop/update/check", nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `class="auth-error"`) {
		t.Fatalf("check error %d: %s", w.Code, w.Body.String())
	}

	// Unsupported / dev build shows "Dev build" message and disables controls
	svc.mu.Lock()
	svc.supported = false
	svc.status.CurrentVersion = "dev"
	svc.status.LastError = ""
	svc.mu.Unlock()
	w = doReq(h, "GET", "/ui/desktop/update/panel", nil, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Dev build") || !strings.Contains(w.Body.String(), "updates disabled") {
		t.Fatalf("dev panel %d: %s", w.Code, w.Body.String())
	}
}

func TestDesktopUpdateUI_LayoutAndSettingsIntegration(t *testing.T) {
	e := testutil.Env(t, nil)
	// Insert admin and normal human user so GET /settings (which calls auth.me) works end-to-end.
	if _, err := e.DB.Exec(`INSERT INTO users(id,email,name,role,is_agent,created_at,updated_at) VALUES
		('u-adm','adm@x.io','Admin','admin',0,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
		('u-mem','mem@x.io','Member','boardUser',0,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	adm := &ops.Principal{UserID: "u-adm", Role: "admin", Name: "Admin"}
	mem := &ops.Principal{UserID: "u-mem", Role: "boardUser", Name: "Member"}

	render := func(u *ops.Principal, desktop bool, path string) *httptest.ResponseRecorder {
		cfg := config.Config{DesktopMode: desktop, BaseURL: "http://localhost:8080"}
		s := &server.Server{Cfg: cfg, DB: e.DB, Hub: e.Hub, Svc: map[string]any{"config": cfg}}
		mux := http.NewServeMux()
		web.Mount(mux, func(r *http.Request) *ops.Env {
			return &ops.Env{Ctx: r.Context(), DB: s.DB, Hub: s.Hub, Svc: s.Svc, User: u, Req: r}
		})
		return doReq(mux, "GET", path, nil, nil)
	}

	// Desktop mode + admin: layout includes #desktop-update-banner and /settings includes #set-updates + nav link
	w := render(adm, true, "/settings")
	if w.Code != 200 {
		t.Fatalf("admin desktop /settings -> %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`id="desktop-update-banner"`, `hx-get="/ui/desktop/update/banner"`, `data-section="updates"`, `id="set-updates"`, `hx-get="/ui/desktop/update/panel"`} {
		if !strings.Contains(body, want) {
			t.Errorf("admin desktop /settings missing %q", want)
		}
	}

	// Desktop mode + non-admin: banner omitted from layout
	w = render(mem, true, "/settings")
	if w.Code != 200 {
		t.Fatalf("member desktop /settings -> %d", w.Code)
	}
	if strings.Contains(w.Body.String(), `id="desktop-update-banner"`) {
		t.Errorf("member desktop /settings unexpectedly has desktop-update-banner")
	}

	// Non-desktop mode + admin: omitted
	w = render(adm, false, "/settings")
	if w.Code != 200 {
		t.Fatalf("admin non-desktop /settings -> %d", w.Code)
	}
	for _, forbid := range []string{`id="desktop-update-banner"`, `id="set-updates"`, `data-section="updates"`} {
		if strings.Contains(w.Body.String(), forbid) {
			t.Errorf("non-desktop /settings unexpectedly has %q", forbid)
		}
	}
}
