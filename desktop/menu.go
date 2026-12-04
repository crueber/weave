package main

import "github.com/wailsapp/wails/v3/pkg/application"

const checkUpdatesLabel = "Check for Updates…"

// appMenu builds the native application menu from Wails' default menu (preserving Reload, Edit,
// Window, and Cmd/Ctrl+0/+/- zoom controls) and adds "Check for Updates…".
func appMenu(onCheckUpdates func()) *application.Menu {
	return configureMenu(application.DefaultApplicationMenu(), onCheckUpdates)
}

func configureMenu(m *application.Menu, onCheckUpdates func()) *application.Menu {
	if m == nil {
		return nil
	}
	// Wails' default Help menu includes a "Learn More" item that navigates the current window to wails.io;
	// replace it so the embedded Weave window never navigates away to wails.io.
	if learnMore := m.FindByLabel("Learn More"); learnMore != nil {
		m.RemoveMenuItem(learnMore)
	}
	if onCheckUpdates != nil {
		// On macOS, place "Check for Updates…" inside the Help menu (or App menu if present) so it is
		// consistently discoverable across macOS, Linux, and Windows.
		target := m.FindByLabel("Help")
		if target != nil && target.GetSubmenu() != nil {
			sub := target.GetSubmenu()
			if sub.ItemAt(0) != nil {
				sub.AddSeparator()
			}
			sub.Add(checkUpdatesLabel).OnClick(func(*application.Context) {
				onCheckUpdates()
			})
		} else {
			sub := m.AddSubmenu("Help")
			sub.Add(checkUpdatesLabel).OnClick(func(*application.Context) {
				onCheckUpdates()
			})
		}
	}
	return m
}
