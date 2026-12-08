package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
)

type FontFile struct {
	Path string `json:"path"`
	Size uint64 `json:"size"`
}

type FontReadError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e FontReadError) Error() string {
	b, _ := json.Marshal(e)
	return string(b)
}

var fontExtensions = map[string]bool{
	".ttf": true, ".otf": true, ".ttc": true, ".otc": true, ".dfont": true,
}

type FontsState struct {
	mu      sync.Mutex
	listed  map[string]bool
	cached  []FontFile
	app     core.App
}

func NewFontsState() *FontsState {
	return &FontsState{
		listed: make(map[string]bool),
	}
}

func (f *FontsState) RegisterHandlers(r *ipc.Router) {
	r.Bind("font_files", f.handleFontFiles)
	r.Bind("family_font_files", f.handleFamilyFontFiles)
	r.Bind("read_font_file", f.handleReadFontFile)
}

func systemFontDirs() []string {
	var dirs []string
	if runtime.GOOS == "darwin" {
		dirs = append(dirs, "/System/Library/Fonts", "/Library/Fonts")
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, "Library", "Fonts"))
		}
	} else {
		dirs = append(dirs, "/usr/share/fonts", "/usr/local/share/fonts")
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, ".local", "share", "fonts"), filepath.Join(home, ".fonts"))
		}
	}
	return dirs
}

func scanSystemFontFiles() []FontFile {
	seen := make(map[string]uint64)
	for _, root := range systemFontDirs() {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d == nil || d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(p))
			if !fontExtensions[ext] {
				return nil
			}
			if _, exists := seen[p]; exists {
				return nil
			}
			info, err := os.Stat(p)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			seen[p] = uint64(info.Size())
			return nil
		})
	}
	out := make([]FontFile, 0, len(seen))
	for p, sz := range seen {
		out = append(out, FontFile{Path: p, Size: sz})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (f *FontsState) listAll() []FontFile {
	f.mu.Lock()
	if len(f.cached) > 0 {
		out := make([]FontFile, len(f.cached))
		copy(out, f.cached)
		f.mu.Unlock()
		return out
	}
	f.mu.Unlock()

	files := scanSystemFontFiles()
	f.mu.Lock()
	f.cached = files
	for _, ff := range files {
		f.listed[ff.Path] = true
	}
	out := make([]FontFile, len(files))
	copy(out, files)
	f.mu.Unlock()
	return out
}

func (f *FontsState) handleFontFiles(_ context.Context, _ json.RawMessage) (any, error) {
	return f.listAll(), nil
}

func normalizeFontToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (f *FontsState) handleFamilyFontFiles(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Family string `json:"family"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	needle := normalizeFontToken(args.Family)
	if needle == "" {
		return []FontFile{}, nil
	}
	all := f.listAll()
	matches := make([]FontFile, 0)
	for _, ff := range all {
		base := normalizeFontToken(strings.TrimSuffix(filepath.Base(ff.Path), filepath.Ext(ff.Path)))
		if strings.Contains(base, needle) {
			matches = append(matches, ff)
		}
	}
	return matches, nil
}

func (f *FontsState) handleReadFontFile(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Path   string      `json:"path"`
		Ranges [][2]uint64 `json:"ranges"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	f.mu.Lock()
	ok := f.listed[args.Path]
	f.mu.Unlock()
	if !ok {
		return nil, FontReadError{Code: "not-listed", Message: "The file is not a font file the system lists"}
	}
	data, err := readFileRanges(args.Path, args.Ranges)
	if err != nil {
		return nil, FontReadError{Code: "failed", Message: err.Error()}
	}
	return ipc.BinaryResponse(data), nil
}

func readFileRanges(path string, ranges [][2]uint64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defer file.Close()

	var total uint64
	for _, r := range ranges {
		total += r[1]
	}
	out := make([]byte, 0, total)
	for _, r := range ranges {
		pos, length := int64(r[0]), int(r[1])
		if _, err := file.Seek(pos, io.SeekStart); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		chunk := make([]byte, length)
		if _, err := io.ReadFull(file, chunk); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, chunk...)
	}
	return out, nil
}

// StartWatcher monitors user/system font folders and emits "fonts:changed" after quiet periods.
func (f *FontsState) StartWatcher(ctx context.Context, app core.App) {
	f.mu.Lock()
	f.app = app
	f.mu.Unlock()

	go func() {
		watchDirs := []string{"/Library/Fonts"}
		if home, err := os.UserHomeDir(); err == nil {
			watchDirs = append(watchDirs, filepath.Join(home, "Library", "Fonts"))
		}
		snapshot := func() map[string]time.Time {
			m := make(map[string]time.Time)
			for _, d := range watchDirs {
				if info, err := os.Stat(d); err == nil {
					m[d] = info.ModTime()
				}
			}
			return m
		}
		prev := snapshot()
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cur := snapshot()
				changed := len(cur) != len(prev)
				if !changed {
					for k, v := range cur {
						if prev[k] != v {
							changed = true
							break
						}
					}
				}
				if changed {
					prev = cur
					f.mu.Lock()
					f.cached = nil
					f.listed = make(map[string]bool)
					a := f.app
					f.mu.Unlock()
					if a != nil {
						_ = a.Emit("fonts:changed", nil)
					}
				}
			}
		}
	}()
}
