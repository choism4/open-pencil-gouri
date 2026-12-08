package main

import (
	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/runtime/darwin"
)

// AppHost abstracts the multi-window and event emission methods used by domain states.
type AppHost interface {
	Emit(event string, payload any) error
	EmitTo(label string, event string, payload any) error
	CreateWindow(opts core.WindowOptions) (core.Window, error)
	WindowExists(label string) bool
	FocusWindow(label string) error
	ShowWindow(label string) error
	HideWindow(label string) error
	EvalWindow(label, js string) error
}

type darwinAppHost struct {
	app *darwin.App
}

func (d darwinAppHost) Emit(event string, payload any) error { return d.app.Emit(event, payload) }
func (d darwinAppHost) EmitTo(label, event string, payload any) error {
	return d.app.EmitTo(label, event, payload)
}
func (d darwinAppHost) CreateWindow(opts core.WindowOptions) (core.Window, error) {
	return d.app.CreateWindow(opts)
}
func (d darwinAppHost) WindowExists(label string) bool      { return d.app.WindowExists(label) }
func (d darwinAppHost) FocusWindow(label string) error      { return d.app.FocusWindow(label) }
func (d darwinAppHost) ShowWindow(label string) error       { return d.app.ShowWindow(label) }
func (d darwinAppHost) HideWindow(label string) error       { return d.app.HideWindow(label) }
func (d darwinAppHost) EvalWindow(label, js string) error {
	if w, ok := d.app.GetWindow(label); ok && w != nil {
		return w.Eval(js)
	}
	return nil
}
