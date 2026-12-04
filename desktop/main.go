package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/crueber/weave/internal/desktop"
	"github.com/crueber/weave/internal/desktopupdate"
	"github.com/crueber/weave/internal/relsign"
	"github.com/crueber/weave/internal/version"

	_ "github.com/crueber/weave/internal/all"
)

const (
	externalLinkPrefix = "open-external:"
	singleInstanceID   = "crueber.weave"
)

// externalLinkScript intercepts clicks on external (non-local) http/https links and mailto links,
// routing them through Wails' native message bridge to the OS browser/mail client instead of
// navigating the desktop webview away from the local Weave server.
// Same-origin links marked target="_blank" (other than downloads) navigate in-window because Wails'
// single-window webviews do not spawn popup windows on macOS/Linux.
const externalLinkScript = `(function(){
  if (window.__weaveDesktopLinks) return;
  window.__weaveDesktopLinks = true;
  document.addEventListener('click', function(e) {
    if (e.defaultPrevented || e.button !== 0) return;
    var el = e.target && e.target.closest ? e.target.closest('a[href]') : null;
    if (!el) return;
    var raw = el.getAttribute('href');
    if (!raw || raw.charAt(0) === '#') return;
    var u;
    try { u = new URL(el.href, window.location.href); } catch (_) { return; }
    if (u.protocol === 'mailto:' || ((u.protocol === 'http:' || u.protocol === 'https:') && u.host !== window.location.host)) {
      e.preventDefault();
      e.stopPropagation();
      if (window._wails && typeof window._wails.invoke === 'function') {
        window._wails.invoke('` + externalLinkPrefix + `' + u.href);
      }
      return;
    }
    if (u.origin === window.location.origin && el.getAttribute('target') === '_blank' && !el.hasAttribute('download')) {
      e.preventDefault();
      window.location.assign(u.href);
    }
  }, true);
})();`

func main() { os.Exit(run()) }

func run() int {
	dataDir := desktop.UserDataDir()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()

	var (
		wapp      *application.App
		win       *application.WebviewWindow
		inst      *desktop.Instance
		tracker   *windowTracker
		cleanOnce sync.Once
	)

	statePath := filepath.Join(dataDir, windowStateFile)
	cleanupAll := func() {
		cleanOnce.Do(func() {
			cancelApp()
			if tracker != nil {
				tracker.stopSaving()
				if ws, ok := tracker.snapshot(); ok {
					if err := saveWindowState(statePath, ws); err != nil {
						logger.Warn("desktop: could not save window state", "err", err)
					}
				}
			}
			if inst != nil {
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := inst.Shutdown(stopCtx); err != nil {
					logger.Warn("desktop: server shutdown did not finish in time", "err", err)
				}
			}
		})
	}

	updater := newUpdater(dataDir, version.Version, logger, func() {
		if wapp != nil {
			wapp.Quit()
		}
	})

	wapp = application.New(application.Options{
		Name:        "Weave",
		Description: "Project management for people and AI agents",
		Logger:      logger,
		Assets: application.AssetOptions{
			Handler:        http.NotFoundHandler(),
			DisableLogging: true,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: singleInstanceID,
			OnSecondInstanceLaunch: func(application.SecondInstanceData) {
				if win != nil {
					if win.IsMinimised() {
						win.UnMinimise()
					}
					win.Show()
					win.Focus()
				}
			},
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		RawMessageHandler: func(_ application.Window, message string, originInfo *application.OriginInfo) {
			raw, ok := strings.CutPrefix(message, externalLinkPrefix)
			if !ok || inst == nil {
				return
			}
			if !isAllowedBridgeOrigin(originInfo, inst.URL()) {
				return
			}
			if safeURL, ok := parseExternalURL(raw, inst.URL()); ok {
				if err := wapp.Browser.OpenURL(safeURL); err != nil {
					logger.Warn("desktop: open external URL failed", "url", safeURL, "err", err)
				}
			}
		},
		OnShutdown: cleanupAll,
	})

	var err error
	inst, err = desktop.Start(appCtx, desktop.Options{
		DataDir: dataDir,
		Version: version.Version,
		Updater: updater,
	})
	if err != nil {
		var already *desktop.ErrAlreadyRunning
		if errors.As(err, &already) {
			return 0
		}
		return fail("cannot start Weave", err)
	}

	if updater != nil && updater.Supported() {
		updater.StartDaily(appCtx)
	}

	wapp.Menu.SetApplicationMenu(appMenu(func() {
		checkForUpdates(appCtx, wapp, win, updater)
	}))

	saved := loadWindowState(statePath)
	bg := backgroundFor("system", wapp.Env.IsDarkMode)
	wopts := windowOptions(inst.URL(), saved, bg, version.Version == "dev")
	win = wapp.Window.NewWithOptions(wopts)

	tracker = trackWindow(win, saved, wopts.Width, wopts.Height)
	tracker.setSave(func(ws windowState) {
		if err := saveWindowState(statePath, ws); err != nil && appCtx.Err() == nil {
			logger.Warn("desktop: could not save window state", "err", err)
		}
	})

	var readyOnce sync.Once
	win.OnWindowEvent(events.Common.WindowRuntimeReady, func(*application.WindowEvent) {
		readyOnce.Do(func() {
			tracker.calibrate()
		})
	})

	for _, ev := range []events.WindowEventType{
		events.Linux.WindowLoadFinished,
		events.Mac.WebViewDidFinishNavigation,
		events.Windows.WebViewNavigationCompleted,
	} {
		win.OnWindowEvent(ev, func(*application.WindowEvent) {
			win.ExecJS(externalLinkScript)
		})
	}

	err = wapp.Run()
	cleanupAll()
	if err != nil {
		return fail("application stopped with an error", err)
	}
	return 0
}

func checkForUpdates(ctx context.Context, wapp *application.App, win *application.WebviewWindow, updater *desktopupdate.Updater) {
	if updater == nil || !updater.Supported() {
		if wapp != nil {
			wapp.Dialog.Info().
				SetTitle("Updates Disabled").
				SetMessage("Automatic update checks are disabled in local/dev builds.").
				Show()
		}
		return
	}
	go func() {
		st, err := updater.Check(ctx, desktopupdate.TriggerManual)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if wapp != nil {
				wapp.Dialog.Error().
					SetTitle("Update Check Failed").
					SetMessage(err.Error()).
					Show()
			}
			return
		}
		if st.Available != nil {
			if win != nil {
				win.Reload()
				win.Focus()
			}
			if wapp != nil {
				wapp.Dialog.Info().
					SetTitle("Update Available").
					SetMessage(fmt.Sprintf("Weave %s is available. Use the update banner in Weave to install it.", st.Available.Version)).
					Show()
			}
			return
		}
		if wapp != nil {
			wapp.Dialog.Info().
				SetTitle("Weave is Up to Date").
				SetMessage(fmt.Sprintf("Weave %s is the latest version.", version.Version)).
				Show()
		}
	}()
}

func newUpdater(dataDir, ver string, logger *slog.Logger, quit func()) *desktopupdate.Updater {
	disabled := func() *desktopupdate.Updater {
		return desktopupdate.New(desktopupdate.Options{
			CurrentVersion: ver,
			State:          desktopupdate.FileState{Path: desktopupdate.DefaultStatePath(dataDir)},
			Logger:         logger,
		})
	}
	if version.DesktopChannel == "" || version.DesktopReleaseAPI == "" {
		return disabled()
	}
	pubKey := strings.TrimSpace(version.DesktopReleasePubKey)
	if pubKey == "" {
		pubKey = relsign.PublicKey
	}
	ua := "Weave/" + ver
	client := newDownloadClient()
	rel := desktopupdate.NewReleases(version.DesktopChannel, version.DesktopReleaseAPI, client, ua)
	if rel == nil {
		logger.Warn("desktop: unknown update channel or empty releases API; updates disabled", "channel", version.DesktopChannel)
		return disabled()
	}
	exe, err := os.Executable()
	if err == nil {
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
	}
	appImage := desktopupdate.AppImagePath(os.Getenv)
	return desktopupdate.New(desktopupdate.Options{
		Channel:        version.DesktopChannel,
		CurrentVersion: ver,
		PubKey:         pubKey,
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		AppImage:       appImage,
		Releases:       rel,
		ReleaseAPI:     version.DesktopReleaseAPI,
		HTTP:           client,
		UserAgent:      ua,
		State:          desktopupdate.FileState{Path: desktopupdate.DefaultStatePath(dataDir)},
		Installer: &desktopupdate.System{
			GOOS:       runtime.GOOS,
			Exe:        exe,
			PID:        os.Getpid(),
			AppImage:   appImage,
			PowerShell: desktopupdate.PowerShellPath(os.Getenv),
			Run:        desktopupdate.ExecRunner{},
		},
		Quit:   quit,
		Logger: logger,
	})
}

func newDownloadClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.DisableCompression = true
	return &http.Client{
		Transport:     tr,
		CheckRedirect: desktopupdate.RedirectPolicy(false),
	}
}

func isAllowedBridgeOrigin(origin *application.OriginInfo, appURL string) bool {
	if origin == nil {
		return true
	}
	if !origin.IsMainFrame {
		return false
	}
	if origin.Origin == "" {
		return true
	}
	ou, err := url.Parse(origin.Origin)
	au, aerr := url.Parse(appURL)
	if err != nil || aerr != nil {
		return false
	}
	return strings.EqualFold(ou.Scheme, au.Scheme) && strings.EqualFold(ou.Host, au.Host)
}

func parseExternalURL(raw, appURL string) (string, bool) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "mailto" {
		if u.Opaque == "" && u.Path == "" {
			return "", false
		}
		return u.String(), true
	}
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host == "127.0.0.1" || host == "::1" {
		return "", false
	}
	if au, err := url.Parse(appURL); err == nil && strings.EqualFold(u.Host, au.Host) {
		return "", false
	}
	return u.String(), true
}

func fail(what string, err error) int {
	fmt.Fprintf(os.Stderr, "weave-desktop: %s: %v\n", what, err)
	return 1
}
