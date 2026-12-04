package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

const (
	minWidth, minHeight         = 1024, 640
	defaultWidth, defaultHeight = 1440, 900
	maxRestoredSize             = 10000
	windowStateFile             = "window.json"
)

// windowState persists the main window's last normal bounds and maximised state.
type windowState struct {
	X         int  `json:"x"`
	Y         int  `json:"y"`
	W         int  `json:"w"`
	H         int  `json:"h"`
	Maximised bool `json:"maximised"`
}

// Window background before the webview paints (no white flash): matches --bg in internal/web/static/weave.css.
var (
	lightBackground = application.NewRGBA(245, 242, 236, 255) // #f5f2ec
	darkBackground  = application.NewRGBA(20, 18, 15, 255)    // #14120f
)

// backgroundFor maps the theme ("dark", "light", or "system") to the initial window background.
func backgroundFor(theme string, systemIsDark func() bool) application.RGBA {
	switch theme {
	case "dark":
		return darkBackground
	case "light":
		return lightBackground
	}
	if systemIsDark != nil && systemIsDark() {
		return darkBackground
	}
	return lightBackground
}

// windowOptions restores the saved size and position, falling back to the default centred window.
func windowOptions(appURL string, saved *windowState, bg application.RGBA, dev bool) application.WebviewWindowOptions {
	o := application.WebviewWindowOptions{
		Title:              "Weave",
		Width:              defaultWidth,
		Height:             defaultHeight,
		MinWidth:           minWidth,
		MinHeight:          minHeight,
		URL:                appURL,
		BackgroundColour:   bg,
		DevToolsEnabled:    dev,
		ZoomControlEnabled: true,
		UseApplicationMenu: true,
	}
	if saved == nil || saved.W < minWidth || saved.H < minHeight || saved.W > maxRestoredSize || saved.H > maxRestoredSize ||
		saved.X < -maxRestoredSize || saved.X > maxRestoredSize || saved.Y < -maxRestoredSize || saved.Y > maxRestoredSize {
		return o
	}
	o.Width, o.Height = saved.W, saved.H
	o.InitialPosition, o.X, o.Y = application.WindowXY, saved.X, saved.Y
	if saved.Maximised {
		o.StartState = application.WindowStateMaximised
	}
	return o
}

func loadWindowState(path string) *windowState {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st windowState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil
	}
	return &st
}

func saveWindowState(path string, st windowState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".window-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// saveDebounce is how long after the last move/resize the window state is written to window.json.
const saveDebounce = time.Second

// windowTracker remembers the window's last normal bounds and maximised state in memory (no disk writes while
// the user drags); a debounced save and shutdown write them to window.json.
//
// Native size reporting and the size requested at creation differ by the platform's window chrome (a macOS title bar
// reports ~30 px more than was asked for) and by screen clamping. calibrate measures that difference once, when the
// window has just appeared at the size we asked for, and snapshot subtracts it, so a restored window does not grow
// on every launch.
type windowTracker struct {
	mu         sync.Mutex
	win        *application.WebviewWindow
	state      windowState
	haveState  bool
	reqW, reqH int
	dw, dh     int
	calibrated bool

	save     func(windowState)
	debounce time.Duration
	timer    *time.Timer
	stopped  bool
}

func trackWindow(win *application.WebviewWindow, initial *windowState, reqW, reqH int) *windowTracker {
	t := &windowTracker{win: win, reqW: reqW, reqH: reqH, debounce: saveDebounce}
	if initial != nil {
		t.state, t.haveState = *initial, true
	}
	for _, ev := range []events.WindowEventType{
		events.Common.WindowDidMove,
		events.Common.WindowDidResize,
		events.Common.WindowMaximise,
		events.Common.WindowUnMaximise,
		events.Common.WindowRestore,
	} {
		win.OnWindowEvent(ev, func(*application.WindowEvent) { t.refresh() })
	}
	return t
}

func (t *windowTracker) setSave(save func(windowState)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.save = save
}

func (t *windowTracker) calibrate() {
	if t.win.IsMaximised() {
		return
	}
	b := t.win.Bounds()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.calibrated || b.Width <= 0 || b.Height <= 0 {
		return
	}
	t.dw, t.dh, t.calibrated = b.Width-t.reqW, b.Height-t.reqH, true
	t.state.X, t.state.Y, t.state.W, t.state.H = b.X, b.Y, t.reqW, t.reqH
	t.haveState = true
}

func (t *windowTracker) refresh() {
	maximised := t.win.IsMaximised()
	var b application.Rect
	if !maximised {
		b = t.win.Bounds()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state.Maximised = maximised
	if !maximised && t.calibrated && b.Width > 0 && b.Height > 0 {
		t.state.X, t.state.Y, t.state.W, t.state.H = b.X, b.Y, b.Width-t.dw, b.Height-t.dh
	}
	t.touchLocked()
}

func (t *windowTracker) touchLocked() {
	if t.save == nil || t.stopped {
		return
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(t.debounce, func() {
		if st, ok := t.snapshot(); ok {
			t.mu.Lock()
			stopped, save := t.stopped, t.save
			t.mu.Unlock()
			if !stopped && save != nil {
				save(st)
			}
		}
	})
}

func (t *windowTracker) stopSaving() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	if t.timer != nil {
		t.timer.Stop()
	}
}

func (t *windowTracker) snapshot() (windowState, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state, t.haveState && t.state.W >= minWidth && t.state.H >= minHeight
}
