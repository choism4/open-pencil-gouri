//go:build windows

package main

import (
	"github.com/choism4/gouri/pkg/core"
	winrt "github.com/choism4/gouri/pkg/runtime/windows"
)

type windowsAppHost struct {
	app      *winrt.App
	entryURL string
}

func newPlatformHost(app core.App, entryURL string) AppHost {
	wApp, _ := app.(*winrt.App)
	return windowsAppHost{app: wApp, entryURL: entryURL}
}

func (w windowsAppHost) Emit(event string, payload any) error { return w.app.Emit(event, payload) }
func (w windowsAppHost) EmitTo(label, event string, payload any) error {
	return w.app.EmitTo(label, event, payload)
}
func (w windowsAppHost) CreateWindow(opts core.WindowOptions) (core.Window, error) {
	return w.app.CreateWindow(opts)
}
func (w windowsAppHost) WindowExists(label string) bool        { return w.app.WindowExists(label) }
func (w windowsAppHost) FocusWindow(label string) error        { return w.app.FocusWindow(label) }
func (w windowsAppHost) ShowWindow(label string) error         { return w.app.ShowWindow(label) }
func (w windowsAppHost) HideWindow(label string) error         { return w.app.HideWindow(label) }
func (w windowsAppHost) SetMenu(items []core.MenuItem) error   { return w.app.SetMenu(items) }

func (w windowsAppHost) EvalWindow(label, js string) error {
	if w.app == nil {
		return nil
	}
	if win, ok := w.app.GetWindow(label); ok && win != nil {
		return win.Eval(js)
	}
	return nil
}

func (w windowsAppHost) ReloadWindow(label string) error {
	if w.app == nil {
		return nil
	}
	if win, ok := w.app.GetWindow(label); ok && win != nil {
		url := w.entryURL
		if url == "" {
			url = "gouri://localhost/"
		}
		return win.LoadURL(url)
	}
	return nil
}
