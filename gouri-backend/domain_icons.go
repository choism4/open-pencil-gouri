package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/choism4/gouri/pkg/ipc"
)

const coreGlyphsResourcesDir = "/System/Library/CoreServices/CoreGlyphs.bundle/Contents/Resources"

type SFSymbolsCatalogue struct {
	Names    []string            `json:"names"`
	Keywords map[string][]string `json:"keywords"`
}

type SFSymbolsState struct {
	mu            sync.Mutex
	cachedCatalog *string
	catalogLoaded bool
}

func NewSFSymbolsState() *SFSymbolsState {
	return &SFSymbolsState{}
}

func (s *SFSymbolsState) RegisterHandlers(r *ipc.Router) {
	r.Bind("sf_symbols_catalogue", s.handleCatalogue)
	r.Bind("sf_symbols_render", s.handleRender)
}

func readPlistJSON(path string, dst any) error {
	out, err := exec.Command("plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		return err
	}
	return json.Unmarshal(out, dst)
}

func currentMacOSVersion() [3]int {
	out, err := exec.Command("sw_vers", "-productVersion").Output()
	if err != nil {
		return [3]int{0, 0, 0}
	}
	return parseOSVersion(strings.TrimSpace(string(out)))
}

func parseOSVersion(text string) [3]int {
	parts := strings.Split(text, ".")
	var v [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		v[i], _ = strconv.Atoi(parts[i])
	}
	return v
}

func osVersionAtLeast(running, needed [3]int) bool {
	for i := 0; i < 3; i++ {
		if running[i] != needed[i] {
			return running[i] > needed[i]
		}
	}
	return true
}

func loadSFSymbolsCatalogue() *string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	running := currentMacOSVersion()
	if !osVersionAtLeast(running, [3]int{14, 0, 0}) {
		return nil
	}
	var order []string
	if err := readPlistJSON(filepath.Join(coreGlyphsResourcesDir, "symbol_order.plist"), &order); err != nil {
		return nil
	}
	var avail struct {
		Symbols       map[string]string            `json:"symbols"`
		YearToRelease map[string]map[string]string `json:"year_to_release"`
	}
	if err := readPlistJSON(filepath.Join(coreGlyphsResourcesDir, "name_availability.plist"), &avail); err != nil {
		return nil
	}
	names := make([]string, 0, len(order))
	for _, name := range order {
		year, ok := avail.Symbols[name]
		if !ok {
			continue
		}
		macVer, ok := avail.YearToRelease[year]["macOS"]
		if !ok {
			continue
		}
		if osVersionAtLeast(running, parseOSVersion(macVer)) {
			names = append(names, name)
		}
	}
	var rawKeywords map[string][]string
	_ = readPlistJSON(filepath.Join(coreGlyphsResourcesDir, "symbol_search.plist"), &rawKeywords)
	keywords := make(map[string][]string, len(rawKeywords))
	for k, v := range rawKeywords {
		if _, ok := avail.Symbols[k]; ok {
			keywords[k] = v
		}
	}
	b, err := json.Marshal(SFSymbolsCatalogue{Names: names, Keywords: keywords})
	if err != nil {
		return nil
	}
	res := string(b)
	return &res
}

func (s *SFSymbolsState) handleCatalogue(_ context.Context, _ json.RawMessage) (any, error) {
	s.mu.Lock()
	if s.catalogLoaded {
		res := s.cachedCatalog
		s.mu.Unlock()
		if res == nil {
			return nil, nil
		}
		return *res, nil
	}
	s.mu.Unlock()

	cat := loadSFSymbolsCatalogue()
	s.mu.Lock()
	s.cachedCatalog = cat
	s.catalogLoaded = true
	s.mu.Unlock()
	if cat == nil {
		return nil, nil
	}
	return *cat, nil
}

// handleRender extracts real vector SVG outlines for SF Symbols via macOS SwiftUI/CoreGraphics/CGPDF.
func (s *SFSymbolsState) handleRender(_ context.Context, payload json.RawMessage) (any, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	if !osVersionAtLeast(currentMacOSVersion(), [3]int{14, 0, 0}) {
		return nil, nil
	}
	var args struct {
		Request string `json:"request"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	var req struct {
		Names     []string `json:"names"`
		Size      float64  `json:"size"`
		Weight    string   `json:"weight"`
		Scale     string   `json:"scale"`
		Rendering string   `json:"rendering"`
		Variable  *float64 `json:"variable"`
	}
	if err := json.Unmarshal([]byte(args.Request), &req); err != nil || len(req.Names) == 0 {
		return "{}", nil
	}
	out, err := renderSFSymbolsNative(args.Request)
	if err != nil || strings.TrimSpace(out) == "" {
		return nil, err
	}
	return strings.TrimSpace(out), nil
}
