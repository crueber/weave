package desktopupdate

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

// Service is the subset of *Updater used by the UI handlers (and fakes in tests).
type Service interface {
	Supported() bool
	StatusSnapshot() Status
	Enabled() bool
	SetEnabled(ctx context.Context, on bool) error
	Check(ctx context.Context, t Trigger) (Status, error)
	Install(ctx context.Context) error
	Dismiss(version string) error
}

type installStarter interface {
	StartInstall() error
}

type bannerView struct {
	Status   Status
	Show     bool
	Polling  bool
	Progress string
	ErrorMsg string
}

type panelView struct {
	Status           Status
	Supported        bool
	Busy             bool
	Done             bool
	LastCheckedLabel string
	PublishedLabel   string
	Progress         string
	ErrorMsg         string
}

func isBusyPhase(p Phase) bool {
	switch p {
	case PhaseChecking, PhaseDownloading, PhaseVerifying, PhaseInstalling:
		return true
	}
	return false
}

func requireDesktopAdmin(c *web.Ctx) (Service, error) {
	if c.Env == nil || !authz.Home(c.Env).AdminConsole {
		return nil, ops.NotFound("desktop")
	}
	desktopMode := false
	switch cfg := c.Env.Svc["config"].(type) {
	case config.Config:
		desktopMode = cfg.DesktopMode
	case *config.Config:
		desktopMode = cfg != nil && cfg.DesktopMode
	}
	if !desktopMode {
		return nil, ops.NotFound("desktop")
	}
	svc, ok := c.Env.Svc["updater"].(Service)
	if !ok || svc == nil {
		return nil, ops.NotFound("desktop")
	}
	return svc, nil
}

func makeBannerView(st Status, errMsg string) bannerView {
	polling := isBusyPhase(st.Phase)
	if errMsg == "" {
		errMsg = st.Error
	}
	show := false
	switch {
	case errMsg != "":
		show = true
	case st.Phase == PhaseDownloading || st.Phase == PhaseVerifying || st.Phase == PhaseInstalling || st.Phase == PhaseRestarting:
		show = true
	case st.Available != nil && !st.IsDismissed():
		show = true
	}
	var prog string
	if st.Phase == PhaseDownloading && st.Progress >= 0 {
		prog = fmt.Sprintf("%d%%", st.Progress)
	}
	return bannerView{
		Status:   st,
		Show:     show,
		Polling:  polling,
		Progress: prog,
		ErrorMsg: errMsg,
	}
}

func makePanelView(supported bool, st Status, done bool, errMsg string) panelView {
	busy := isBusyPhase(st.Phase)
	lastChecked := "Never"
	if !supported {
		lastChecked = "Dev build \u2014 updates disabled"
	} else if st.LastCheckedAt > 0 {
		lastChecked = time.UnixMilli(st.LastCheckedAt).UTC().Format("2006-01-02 15:04 UTC")
	}
	var published string
	if st.Available != nil && st.Available.PublishedAt > 0 {
		published = time.UnixMilli(st.Available.PublishedAt).UTC().Format("2006-01-02")
	}
	var prog string
	if st.Phase == PhaseDownloading && st.Progress >= 0 {
		prog = fmt.Sprintf("%d%%", st.Progress)
	}
	if errMsg == "" {
		if st.Error != "" {
			errMsg = st.Error
		} else if st.LastError != "" {
			errMsg = st.LastError
		}
	}
	return panelView{
		Status:           st,
		Supported:        supported,
		Busy:             busy,
		Done:             done,
		LastCheckedLabel: lastChecked,
		PublishedLabel:   published,
		Progress:         prog,
		ErrorMsg:         errMsg,
	}
}

func init() {
	web.Route("GET /ui/desktop/update/banner", func(c *web.Ctx) error {
		svc, err := requireDesktopAdmin(c)
		if err != nil {
			return err
		}
		return c.RenderBlock("desktop_update.html", "desktop_update_banner", makeBannerView(svc.StatusSnapshot(), ""))
	})

	web.Route("GET /ui/desktop/update/panel", func(c *web.Ctx) error {
		svc, err := requireDesktopAdmin(c)
		if err != nil {
			return err
		}
		return c.RenderBlock("desktop_update.html", "desktop_update_panel", makePanelView(svc.Supported(), svc.StatusSnapshot(), false, ""))
	})

	web.Route("POST /ui/desktop/update/check", func(c *web.Ctx) error {
		svc, err := requireDesktopAdmin(c)
		if err != nil {
			return err
		}
		st, cerr := svc.Check(c.R.Context(), TriggerManual)
		var errMsg string
		if cerr != nil && st.LastError == "" && st.Error == "" {
			errMsg = cerr.Error()
		}
		return c.RenderBlock("desktop_update.html", "desktop_update_panel", makePanelView(svc.Supported(), st, false, errMsg))
	})

	web.Route("POST /ui/desktop/update/toggle", func(c *web.Ctx) error {
		svc, err := requireDesktopAdmin(c)
		if err != nil {
			return err
		}
		if c.R.Body != nil {
			c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		}
		_ = c.R.ParseForm()
		var on bool
		switch strings.ToLower(strings.TrimSpace(c.R.FormValue("enabled"))) {
		case "true", "1", "on":
			on = true
		case "false", "0", "off":
			on = false
		case "":
			on = !svc.Enabled()
		default:
			return ops.Invalid("invalid enabled value")
		}
		var errMsg string
		done := true
		if err := svc.SetEnabled(c.R.Context(), on); err != nil {
			done = false
			errMsg = err.Error()
		}
		return c.RenderBlock("desktop_update.html", "desktop_update_panel", makePanelView(svc.Supported(), svc.StatusSnapshot(), done, errMsg))
	})

	web.Route("POST /ui/desktop/update/install", func(c *web.Ctx) error {
		svc, err := requireDesktopAdmin(c)
		if err != nil {
			return err
		}
		var ierr error
		if starter, ok := svc.(installStarter); ok {
			ierr = starter.StartInstall()
		} else {
			ierr = svc.Install(c.R.Context())
		}
		st := svc.StatusSnapshot()
		var errMsg string
		if ierr != nil && st.Error == "" {
			errMsg = ierr.Error()
		}
		if c.R.URL.Query().Get("view") == "panel" || c.R.Header.Get("HX-Target") == "set-updates" {
			return c.RenderBlock("desktop_update.html", "desktop_update_panel", makePanelView(svc.Supported(), st, false, errMsg))
		}
		return c.RenderBlock("desktop_update.html", "desktop_update_banner", makeBannerView(st, errMsg))
	})

	web.Route("POST /ui/desktop/update/dismiss", func(c *web.Ctx) error {
		svc, err := requireDesktopAdmin(c)
		if err != nil {
			return err
		}
		if c.R.Body != nil {
			c.R.Body = http.MaxBytesReader(c.W, c.R.Body, ops.DefaultMaxBody)
		}
		_ = c.R.ParseForm()
		ver := strings.TrimSpace(c.R.FormValue("version"))
		if ver == "" {
			ver = strings.TrimSpace(c.R.URL.Query().Get("version"))
		}
		if ver == "" {
			if st := svc.StatusSnapshot(); st.Available != nil {
				ver = st.Available.Version
			}
		}
		var errMsg string
		if err := svc.Dismiss(ver); err != nil {
			errMsg = err.Error()
		}
		return c.RenderBlock("desktop_update.html", "desktop_update_banner", makeBannerView(svc.StatusSnapshot(), errMsg))
	})
}
