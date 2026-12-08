package main

import (
	"github.com/choism4/gouri/pkg/core"
)

// AppHost abstracts the multi-window, menu, and event emission methods used by domain states across OSes.
type AppHost interface {
	Emit(event string, payload any) error
	EmitTo(label string, event string, payload any) error
	CreateWindow(opts core.WindowOptions) (core.Window, error)
	WindowExists(label string) bool
	FocusWindow(label string) error
	ShowWindow(label string) error
	HideWindow(label string) error
	EvalWindow(label, js string) error
	ReloadWindow(label string) error
	SetMenu(items []core.MenuItem) error
}
