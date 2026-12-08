//go:build linux

package main

import (
	"github.com/choism4/gouri/pkg/core"
	linuxrt "github.com/choism4/gouri/pkg/runtime/linux"
)

type linuxAppHost struct {
	app      *linuxrt.App
	entryURL string
}

func newPlatformHost(app core.App, entryURL string) AppHost {
	lApp, _ := app.(*linuxrt.App)
	return linuxAppHost{app: lApp, entryURL: entryURL}
}

func (l linuxAppHost) Emit(event string, payload any) error { return l.app.Emit(event, payload) }
func (l linuxAppHost) EmitTo(label, event string, payload any) error {
	return l.app.EmitTo(label, event, payload)
}
func (l linuxAppHost) CreateWindow(opts core.WindowOptions) (core.Window, error) {
	return l.app.CreateWindow(opts)
}
func (l linuxAppHost) WindowExists(label string) bool        { return l.app.WindowExists(label) }
func (l linuxAppHost) FocusWindow(label string) error        { return l.app.FocusWindow(label) }
func (l linuxAppHost) ShowWindow(label string) error         { return l.app.ShowWindow(label) }
func (l linuxAppHost) HideWindow(label string) error         { return l.app.HideWindow(label) }
func (l linuxAppHost) SetMenu(items []core.MenuItem) error   { return l.app.SetMenu(items) }

func (l linuxAppHost) EvalWindow(label, js string) error {
	if l.app == nil {
		return nil
	}
	if w, ok := l.app.GetWindow(label); ok && w != nil {
		return w.Eval(js)
	}
	return nil
}

func (l linuxAppHost) ReloadWindow(label string) error {
	if l.app == nil {
		return nil
	}
	if w, ok := l.app.GetWindow(label); ok && w != nil {
		url := l.entryURL
		if url == "" {
			url = "gouri://localhost/"
		}
		return w.LoadURL(url)
	}
	return nil
}
