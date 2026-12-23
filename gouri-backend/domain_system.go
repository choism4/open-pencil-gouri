package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

const (
	panicFileName     = "last-panic.json"
	systemFrameFile   = "system-window-frame"
	updaterLabel      = "updater"
	memorySettleReads = 6
)

type PanicRecord struct {
	Message  string  `json:"message"`
	Location *string `json:"location"`
	Version  string  `json:"version"`
}

type SystemState struct {
	mu             sync.RWMutex
	appDataDir     string
	appVersion     string
	accentColor    *string
	memoryPressure *string
	app            AppHost
}

func NewSystemState(appDataDir, appVersion string) *SystemState {
	normal := "normal"
	s := &SystemState{
		appDataDir:     appDataDir,
		appVersion:     appVersion,
		memoryPressure: &normal,
	}
	if c := readSystemAccentColor(); c != "" {
		s.accentColor = &c
	}
	if p := readSystemMemoryPressure(); p != "" {
		s.memoryPressure = &p
	}
	return s
}

func (s *SystemState) StartWatchers(ctx context.Context, app AppHost) {
	s.mu.Lock()
	s.app = app
	s.mu.Unlock()

	go s.watchMemoryPressure(ctx)
	go s.watchAccentColor(ctx)
}

func (s *SystemState) RegisterHandlers(r *ipc.Router) {
	r.Bind("webview_version", s.handleWebviewVersion)
	r.Bind("sharing_disabled_by_env", s.handleSharingDisabledByEnv)
	r.Bind("take_last_panic", s.handleTakeLastPanic)
	r.Bind("system_accent_color", s.handleSystemAccentColor)
	r.Bind("memory_pressure", s.handleMemoryPressure)
	r.Bind("open_external_url", s.handleOpenExternalURL)
	r.Bind("open_updater_window", s.handleOpenUpdaterWindow)
	r.Bind("set_compact_window_frame", s.handleSetCompactWindowFrame)
	// Windows 11 snap-layouts overlay is absent in the Pure Go backend; accept
	// maximize button bounds updates so the title bar does not log ERR_UNKNOWN_COMMAND.
	r.Bind("set_maximize_button_bounds", func(_ context.Context, _ json.RawMessage) (any, error) {
		return nil, nil
	})
}

func (s *SystemState) handleWebviewVersion(_ context.Context, _ json.RawMessage) (any, error) {
	v := readWebKitBundleVersion()
	if v == "" {
		return nil, nil
	}
	return v, nil
}

func sharingDisabledByEnv() bool {
	if v, ok := os.LookupEnv("OPENPENCIL_TELEMETRY"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "0", "false", "no":
			return true
		}
	}
	if v, ok := os.LookupEnv("DO_NOT_TRACK"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "0", "false":
		default:
			return true
		}
	}
	return false
}

func (s *SystemState) handleSharingDisabledByEnv(_ context.Context, _ json.RawMessage) (any, error) {
	return sharingDisabledByEnv(), nil
}

func (s *SystemState) handleTakeLastPanic(_ context.Context, _ json.RawMessage) (any, error) {
	rec := takePanicRecord(s.appDataDir)
	if rec == nil {
		return nil, nil
	}
	return rec, nil
}

func writePanicRecord(dir string, rec PanicRecord) {
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, panicFileName), b, 0o644)
}

func takePanicRecord(dir string) *PanicRecord {
	path := filepath.Join(dir, panicFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if err := os.Remove(path); err != nil {
		return nil
	}
	var rec PanicRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil
	}
	return &rec
}

func (s *SystemState) handleSystemAccentColor(_ context.Context, _ json.RawMessage) (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.accentColor == nil {
		return nil, nil
	}
	return *s.accentColor, nil
}

func (s *SystemState) handleMemoryPressure(_ context.Context, _ json.RawMessage) (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.memoryPressure == nil {
		return nil, nil
	}
	return *s.memoryPressure, nil
}

func validateExternalURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" {
		return nil, errors.New("The link is not a valid address")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "mailto":
		return parsed, nil
	default:
		return nil, errors.New("The link does not open in a browser")
	}
}

func openURLInSystemBrowser(rawURL string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", rawURL).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL).Start()
	default:
		return exec.Command("xdg-open", rawURL).Start()
	}
}

func (s *SystemState) handleOpenExternalURL(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	parsed, err := validateExternalURL(args.URL)
	if err != nil {
		return nil, err
	}
	if err := openURLInSystemBrowser(parsed.String()); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *SystemState) handleOpenUpdaterWindow(ctx context.Context, payload json.RawMessage) (any, error) {
	if ipc.WindowLabelFromContext(ctx) != "main" {
		return nil, errors.New("Only the editor opens the Software Update window.")
	}
	var args struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	title := args.Title
	if title == "" {
		title = "Software Update"
	}
	s.mu.RLock()
	app := s.app
	s.mu.RUnlock()
	if app == nil {
		return nil, nil
	}
	if app.WindowExists(updaterLabel) {
		_ = app.FocusWindow(updaterLabel)
		return nil, nil
	}
	visible := true
	_, err := app.CreateWindow(core.WindowOptions{
		Label:     updaterLabel,
		Title:     title,
		Width:     560,
		Height:    520,
		MinWidth:  560,
		MinHeight: 520,
		Resizable: true,
		Visible:   &visible,
		URL:       "gouri://localhost/pages/updater.html",
	})
	return nil, err
}

func rememberCompactFrame(dir string, compact bool) error {
	file := filepath.Join(dir, systemFrameFile)
	if compact {
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, nil, 0o644)
}

func (s *SystemState) handleSetCompactWindowFrame(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Compact bool `json:"compact"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	return nil, rememberCompactFrame(s.appDataDir, args.Compact)
}

func fromDarwinPressureLevel(level uint32) string {
	switch level {
	case 4:
		return "critical"
	case 2:
		return "warning"
	default:
		return "normal"
	}
}

func pressureRank(level string) int {
	switch level {
	case "critical":
		return 2
	case "warning":
		return 1
	default:
		return 0
	}
}

type pressureSettler struct {
	level      string
	hasLevel   bool
	lowerReads int
}

func (p *pressureSettler) next(read string) (string, bool) {
	if p.hasLevel {
		if read == p.level {
			p.lowerReads = 0
			return "", false
		}
		if pressureRank(read) < pressureRank(p.level) {
			p.lowerReads++
			if p.lowerReads < memorySettleReads {
				return "", false
			}
		}
	}
	p.lowerReads = 0
	p.level = read
	p.hasLevel = true
	return read, true
}

func (s *SystemState) watchMemoryPressure(ctx context.Context) {
	var settler pressureSettler
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	check := func() {
		read := readSystemMemoryPressure()
		if next, changed := settler.next(read); changed {
			s.mu.Lock()
			s.memoryPressure = &next
			app := s.app
			s.mu.Unlock()
			if app != nil {
				_ = app.Emit("memory-pressure", next)
			}
		}
	}
	check()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

func (s *SystemState) watchAccentColor(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c := readSystemAccentColor()
			if c == "" {
				continue
			}
			s.mu.Lock()
			changed := s.accentColor == nil || *s.accentColor != c
			if changed {
				cc := c
				s.accentColor = &cc
			}
			app := s.app
			s.mu.Unlock()
			if changed && app != nil {
				_ = app.Emit("system-accent-color", c)
			}
		}
	}
}
