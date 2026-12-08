package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/runtime/darwin/objc"
	pureobjc "github.com/ebitengine/purego/objc"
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
	if c := readMacOSAccentColor(); c != "" {
		s.accentColor = &c
	}
	if p := readDarwinMemoryPressure(); p != "" {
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
}

func (s *SystemState) handleWebviewVersion(_ context.Context, _ json.RawMessage) (any, error) {
	v := readWebKitBundleVersion()
	if v == "" {
		return nil, nil
	}
	return v, nil
}

func readWebKitBundleVersion() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	plistPath := "/System/Library/Frameworks/WebKit.framework/Versions/A/Resources/Info.plist"
	out, err := exec.Command("plutil", "-extract", "CFBundleVersion", "raw", "-o", "-", plistPath).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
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
	if err := exec.Command("open", parsed.String()).Start(); err != nil {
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

func readDarwinMemoryPressure() string {
	if runtime.GOOS != "darwin" {
		return "normal"
	}
	val, err := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return "normal"
	}
	return fromDarwinPressureLevel(val)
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
		read := readDarwinMemoryPressure()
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

func readMacOSAccentColor() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	if err := objc.LoadFrameworks(); err != nil {
		return ""
	}
	var hexColor string
	nsColorCls := objc.Class("NSColor")
	nsColorSpaceCls := objc.Class("NSColorSpace")
	if nsColorCls == 0 || nsColorSpaceCls == 0 {
		return ""
	}
	accent := pureobjc.ID(nsColorCls).Send(objc.Sel("controlAccentColor"))
	if accent == 0 {
		return ""
	}
	srgb := pureobjc.ID(nsColorSpaceCls).Send(objc.Sel("sRGBColorSpace"))
	if srgb == 0 {
		return ""
	}
	converted := accent.Send(objc.Sel("colorUsingColorSpace:"), srgb)
	if converted == 0 {
		return ""
	}
	r := pureobjc.Send[float64](converted, objc.Sel("redComponent"))
	g := pureobjc.Send[float64](converted, objc.Sel("greenComponent"))
	b := pureobjc.Send[float64](converted, objc.Sel("blueComponent"))
	if r < 0 || r > 1 || g < 0 || g > 1 || b < 0 || b > 1 {
		return ""
	}
	hexColor = fmt.Sprintf("#%02X%02X%02X", uint8(r*255+0.5), uint8(g*255+0.5), uint8(b*255+0.5))
	return hexColor
}

func (s *SystemState) watchAccentColor(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c := readMacOSAccentColor()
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
