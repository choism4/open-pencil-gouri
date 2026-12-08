//go:build darwin

package main

import (
	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/runtime/darwin"
)

type darwinAppHost struct {
	app      *darwin.App
	entryURL string
}

func newPlatformHost(app core.App, entryURL string) AppHost {
	dApp, _ := app.(*darwin.App)
	return darwinAppHost{app: dApp, entryURL: entryURL}
}

func (d darwinAppHost) Emit(event string, payload any) error { return d.app.Emit(event, payload) }
func (d darwinAppHost) EmitTo(label, event string, payload any) error {
	return d.app.EmitTo(label, event, payload)
}
func (d darwinAppHost) CreateWindow(opts core.WindowOptions) (core.Window, error) {
	return d.app.CreateWindow(opts)
}
func (d darwinAppHost) WindowExists(label string) bool        { return d.app.WindowExists(label) }
func (d darwinAppHost) FocusWindow(label string) error        { return d.app.FocusWindow(label) }
func (d darwinAppHost) ShowWindow(label string) error         { return d.app.ShowWindow(label) }
func (d darwinAppHost) HideWindow(label string) error         { return d.app.HideWindow(label) }
func (d darwinAppHost) SetMenu(items []core.MenuItem) error   { return d.app.SetMenu(items) }

func (d darwinAppHost) EvalWindow(label, js string) error {
	if d.app == nil {
		return nil
	}
	if w, ok := d.app.GetWindow(label); ok && w != nil {
		return w.Eval(js)
	}
	return nil
}

func (d darwinAppHost) ReloadWindow(label string) error {
	if d.app == nil {
		return nil
	}
	if w, ok := d.app.GetWindow(label); ok && w != nil {
		url := d.entryURL
		if url == "" {
			url = "gouri://localhost/"
		}
		return w.LoadURL(url)
	}
	return nil
}
