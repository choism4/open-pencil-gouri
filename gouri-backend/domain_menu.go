package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

//go:embed assets/menu.json
var menuSchemaJSON []byte

//go:embed assets/app-menu.json
var appMenuSchemaJSON []byte

type menuGroup struct {
	Label   string      `json:"label"`
	Feature *string     `json:"feature"`
	Items   []menuEntry `json:"items"`
}

type menuEntry struct {
	Type           *string     `json:"type"`
	ID             *string     `json:"id"`
	Label          *string     `json:"label"`
	Accelerator    *string     `json:"accelerator"`
	MacAccelerator *string     `json:"macAccelerator"`
	Checkbox       bool        `json:"checkbox"`
	Feature        *string     `json:"feature"`
	Sub            []menuEntry `json:"sub"`
}

type appMenuItem struct {
	Label       string  `json:"label"`
	Accelerator *string `json:"accelerator"`
}

type appMenuFile struct {
	About        appMenuItem `json:"about"`
	CheckUpdates appMenuItem `json:"check-updates"`
	Settings     appMenuItem `json:"settings"`
	Quit         appMenuItem `json:"quit"`
}

type menuApplier interface {
	SetMenu(items []core.MenuItem) error
}

type NativeMenuState struct {
	mu           sync.Mutex
	capabilities DesktopCapabilities
	groups       []menuGroup
	appMenu      appMenuFile
	recentFiles  []string
	features     map[string]bool
	disabled     map[string]bool
	checked      map[string]bool
	barHidden    bool
	applier      menuApplier
}

func NewNativeMenuState(caps DesktopCapabilities) (*NativeMenuState, error) {
	var groups []menuGroup
	if err := json.Unmarshal(menuSchemaJSON, &groups); err != nil {
		return nil, fmt.Errorf("parse menu.json: %w", err)
	}
	var appFile appMenuFile
	if err := json.Unmarshal(appMenuSchemaJSON, &appFile); err != nil {
		return nil, fmt.Errorf("parse app-menu.json: %w", err)
	}
	m := &NativeMenuState{
		capabilities: caps,
		groups:       groups,
		appMenu:      appFile,
		features:     make(map[string]bool),
		disabled:     make(map[string]bool),
		checked:      make(map[string]bool),
	}
	return m, nil
}

func (m *NativeMenuState) SetApplier(a menuApplier) {
	m.mu.Lock()
	m.applier = a
	m.mu.Unlock()
}

func (m *NativeMenuState) RegisterHandlers(r *ipc.Router) {
	r.Bind("set_native_menu_features", m.handleSetFeatures)
	r.Bind("set_native_menu_bar_shown", m.handleSetBarShown)
	r.Bind("set_native_menu_disabled", m.handleSetDisabled)
	r.Bind("native_menu_checked", m.handleGetChecked)
	r.Bind("set_native_menu_checked", m.handleSetChecked)
}

func (m *NativeMenuState) SetRecentFiles(paths []string) error {
	m.mu.Lock()
	m.recentFiles = append([]string(nil), paths...)
	items := m.buildMenuLocked()
	applier := m.applier
	m.mu.Unlock()
	if applier != nil {
		return applier.SetMenu(items)
	}
	return nil
}

func (m *NativeMenuState) InitialMenu() []core.MenuItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buildMenuLocked()
}

func (m *NativeMenuState) handleSetFeatures(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.features = make(map[string]bool, len(args.Features))
	for _, f := range args.Features {
		m.features[f] = true
	}
	items := m.buildMenuLocked()
	applier := m.applier
	m.mu.Unlock()
	if applier != nil {
		return nil, applier.SetMenu(items)
	}
	return nil, nil
}

func (m *NativeMenuState) handleSetBarShown(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Shown bool `json:"shown"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.barHidden = !args.Shown
	m.mu.Unlock()
	return nil, nil
}

func (m *NativeMenuState) handleSetDisabled(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	m.mu.Lock()
	next := make(map[string]bool, len(args.IDs))
	for _, id := range args.IDs {
		next[id] = true
	}
	changed := len(next) != len(m.disabled)
	if !changed {
		for k := range next {
			if !m.disabled[k] {
				changed = true
				break
			}
		}
	}
	m.disabled = next
	var items []core.MenuItem
	applier := m.applier
	if changed && applier != nil {
		items = m.buildMenuLocked()
	}
	m.mu.Unlock()
	if changed && applier != nil {
		return nil, applier.SetMenu(items)
	}
	return nil, nil
}

func isSchemaCheckItem(entries []menuEntry, id string) bool {
	for _, e := range entries {
		if e.Checkbox && e.ID != nil && *e.ID == id {
			return true
		}
		if isSchemaCheckItem(e.Sub, id) {
			return true
		}
	}
	return false
}

func (m *NativeMenuState) hasCheckItemLocked(id string) bool {
	for _, g := range m.groups {
		if isSchemaCheckItem(g.Items, id) {
			return true
		}
	}
	return false
}

func (m *NativeMenuState) handleGetChecked(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasCheckItemLocked(args.ID) {
		return nil, fmt.Errorf("Menu item not found: %s", args.ID)
	}
	if v, ok := m.checked[args.ID]; ok {
		return v, nil
	}
	return true, nil
}

func (m *NativeMenuState) handleSetChecked(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		ID      string `json:"id"`
		Checked bool   `json:"checked"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if !m.hasCheckItemLocked(args.ID) {
		m.mu.Unlock()
		return nil, fmt.Errorf("Menu item is not a check item: %s", args.ID)
	}
	m.checked[args.ID] = args.Checked
	items := m.buildMenuLocked()
	applier := m.applier
	m.mu.Unlock()
	if applier != nil {
		return nil, applier.SetMenu(items)
	}
	return nil, nil
}

// ToggleIfCheckbox flips the checked state when a checkbox menu item is clicked natively.
func (m *NativeMenuState) ToggleIfCheckbox(id string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	if !m.hasCheckItemLocked(id) {
		m.mu.Unlock()
		return
	}
	cur := true
	if v, ok := m.checked[id]; ok {
		cur = v
	}
	m.checked[id] = !cur
	items := m.buildMenuLocked()
	applier := m.applier
	m.mu.Unlock()
	if applier != nil {
		_ = applier.SetMenu(items)
	}
}

func (m *NativeMenuState) buildMenuLocked() []core.MenuItem {
	menus := make([]core.MenuItem, 0, len(m.groups)+1)

	// macOS Application Menu
	if runtime.GOOS == "darwin" {
		appSub := []core.MenuItem{
			{Label: m.appMenu.About.Label, Role: "about"},
		}
		if m.capabilities.SelfUpdate {
			acc := ""
			if m.appMenu.CheckUpdates.Accelerator != nil {
				acc = *m.appMenu.CheckUpdates.Accelerator
			}
			appSub = append(appSub, core.MenuItem{ID: "check-updates", Label: m.appMenu.CheckUpdates.Label, Accelerator: acc})
		}
		settingsAcc := ""
		if m.appMenu.Settings.Accelerator != nil {
			settingsAcc = *m.appMenu.Settings.Accelerator
		}
		quitAcc := ""
		if m.appMenu.Quit.Accelerator != nil {
			quitAcc = *m.appMenu.Quit.Accelerator
		}
		appSub = append(appSub,
			core.MenuItem{Role: "separator"},
			core.MenuItem{ID: "settings", Label: m.appMenu.Settings.Label, Accelerator: settingsAcc},
			core.MenuItem{Role: "separator"},
			core.MenuItem{Label: "Hide OpenPencil", Role: "hide", Accelerator: "Cmd+H"},
			core.MenuItem{Label: "Hide Others", Role: "hideOthers", Accelerator: "Alt+Cmd+H"},
			core.MenuItem{Label: "Show All", Role: "showAll"},
			core.MenuItem{Role: "separator"},
			core.MenuItem{ID: "quit", Label: m.appMenu.Quit.Label, Accelerator: quitAcc},
		)
		menus = append(menus, core.MenuItem{Label: "OpenPencil", Submenu: appSub})
	}

	for _, g := range m.groups {
		if g.Feature != nil && !m.features[*g.Feature] {
			continue
		}
		menus = append(menus, core.MenuItem{
			Label:   g.Label,
			Submenu: m.buildEntriesLocked(g.Items),
		})
	}
	return menus
}

func (m *NativeMenuState) buildEntriesLocked(items []menuEntry) []core.MenuItem {
	filtered := make([]menuEntry, 0, len(items))
	for _, entry := range items {
		if runtime.GOOS == "darwin" && entry.ID != nil && (*entry.ID == "settings" || *entry.ID == "check-updates") {
			continue
		}
		if entry.Feature != nil && !m.features[*entry.Feature] {
			continue
		}
		isSep := entry.Type != nil && *entry.Type == "separator"
		if isSep && (len(filtered) == 0 || (filtered[len(filtered)-1].Type != nil && *filtered[len(filtered)-1].Type == "separator")) {
			continue
		}
		filtered = append(filtered, entry)
	}
	if len(filtered) > 0 && filtered[len(filtered)-1].Type != nil && *filtered[len(filtered)-1].Type == "separator" {
		filtered = filtered[:len(filtered)-1]
	}

	out := make([]core.MenuItem, 0, len(filtered))
	for _, entry := range filtered {
		if entry.Type != nil && *entry.Type == "separator" {
			out = append(out, core.MenuItem{Role: "separator"})
			continue
		}
		label := ""
		if entry.Label != nil {
			label = *entry.Label
		}
		id := ""
		if entry.ID != nil {
			id = *entry.ID
		}
		if id == "open-recent" {
			out = append(out, m.buildRecentMenuLocked(label))
			continue
		}
		if len(entry.Sub) > 0 {
			out = append(out, core.MenuItem{
				ID:      id,
				Label:   label,
				Submenu: m.buildEntriesLocked(entry.Sub),
			})
			continue
		}
		if runtime.GOOS == "darwin" {
			switch id {
			case "copy":
				out = append(out, core.MenuItem{Label: label, Role: "copy", Accelerator: "Cmd+C"})
				continue
			case "cut":
				out = append(out, core.MenuItem{Label: label, Role: "cut", Accelerator: "Cmd+X"})
				continue
			case "paste":
				out = append(out, core.MenuItem{Label: label, Role: "paste", Accelerator: "Cmd+V"})
				continue
			}
		}
		acc := ""
		if runtime.GOOS == "darwin" && entry.MacAccelerator != nil {
			acc = *entry.MacAccelerator
		} else if entry.Accelerator != nil {
			acc = *entry.Accelerator
		}
		enabled := !(id != "" && m.disabled[id])
		var checkedPtr *bool
		if entry.Checkbox {
			checked := true
			if v, ok := m.checked[id]; ok {
				checked = v
			}
			checkedPtr = &checked
		}
		out = append(out, core.MenuItem{
			ID:          id,
			Label:       label,
			Accelerator: acc,
			Enabled:     &enabled,
			Checked:     checkedPtr,
		})
	}
	return out
}

func recentFileLabel(p string) string {
	base := filepath.Base(p)
	parentDir := filepath.Dir(p)
	parentName := filepath.Base(parentDir)
	if parentName != "" && parentName != "." && parentName != string(filepath.Separator) {
		return fmt.Sprintf("%s — %s", base, parentName)
	}
	return base
}

func (m *NativeMenuState) buildRecentMenuLocked(label string) core.MenuItem {
	sub := make([]core.MenuItem, 0, len(m.recentFiles)+2)
	for i, p := range m.recentFiles {
		sub = append(sub, core.MenuItem{
			ID:    fmt.Sprintf("open-recent:%d", i),
			Label: recentFileLabel(p),
		})
	}
	if len(m.recentFiles) > 0 {
		sub = append(sub,
			core.MenuItem{Role: "separator"},
			core.MenuItem{ID: "clear-recent-files", Label: "Clear Menu"},
		)
	}
	recentEnabled := len(m.recentFiles) > 0
	return core.MenuItem{
		ID:      "open-recent",
		Label:   label,
		Enabled: &recentEnabled,
		Submenu: sub,
	}
}
