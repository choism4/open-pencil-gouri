package main

import (
	"context"
	"encoding/binary"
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
	"unicode/utf16"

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
	mu          sync.Mutex
	listed      map[string]bool
	cached      []FontFile
	familyIndex map[string][]FontFile
	app         core.App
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
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, "/System/Library/Fonts", "/Library/Fonts")
		if home, err := os.UserHomeDir(); err == nil {
			dirs = append(dirs, filepath.Join(home, "Library", "Fonts"))
		}
	case "windows":
		if windir := os.Getenv("WINDIR"); windir != "" {
			dirs = append(dirs, filepath.Join(windir, "Fonts"))
		} else {
			dirs = append(dirs, `C:\Windows\Fonts`)
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			dirs = append(dirs, filepath.Join(local, "Microsoft", "Windows", "Fonts"))
		}
	default:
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

// extractOpenTypeFamilyNames reads NameID 1 (Family) and NameID 16 (Typographic Family)
// from TrueType/OpenType (.ttf, .otf) and TrueType Collection (.ttc, .otc) 'name' tables.
func extractOpenTypeFamilyNames(path string) []string {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()

	var head [12]byte
	if _, err := io.ReadFull(file, head[:]); err != nil {
		return nil
	}
	tag := string(head[:4])
	var offsets []uint32
	if tag == "ttcf" {
		numFonts := binary.BigEndian.Uint32(head[8:12])
		if numFonts == 0 || numFonts > 256 {
			return nil
		}
		offsets = make([]uint32, numFonts)
		for i := uint32(0); i < numFonts; i++ {
			var offBuf [4]byte
			if _, err := io.ReadFull(file, offBuf[:]); err != nil {
				return nil
			}
			offsets[i] = binary.BigEndian.Uint32(offBuf[:])
		}
	} else {
		offsets = []uint32{0}
	}

	seen := make(map[string]bool)
	var names []string
	for _, baseOff := range offsets {
		for _, n := range readSFNTNameTable(file, int64(baseOff)) {
			if n != "" && !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	return names
}

func readSFNTNameTable(file *os.File, sfntOffset int64) []string {
	if _, err := file.Seek(sfntOffset, io.SeekStart); err != nil {
		return nil
	}
	var sfntHeader [12]byte
	if _, err := io.ReadFull(file, sfntHeader[:]); err != nil {
		return nil
	}
	numTables := int(binary.BigEndian.Uint16(sfntHeader[4:6]))
	if numTables <= 0 || numTables > 128 {
		return nil
	}
	var nameOff, nameLen uint32
	for i := 0; i < numTables; i++ {
		var rec [16]byte
		if _, err := io.ReadFull(file, rec[:]); err != nil {
			return nil
		}
		if string(rec[:4]) == "name" {
			nameOff = binary.BigEndian.Uint32(rec[8:12])
			nameLen = binary.BigEndian.Uint32(rec[12:16])
			break
		}
	}
	if nameLen < 6 || nameLen > 4*1024*1024 {
		return nil
	}
	table := make([]byte, nameLen)
	if _, err := file.Seek(int64(nameOff), io.SeekStart); err != nil {
		return nil
	}
	if _, err := io.ReadFull(file, table); err != nil {
		return nil
	}
	count := int(binary.BigEndian.Uint16(table[2:4]))
	storageOff := int(binary.BigEndian.Uint16(table[4:6]))
	if storageOff > len(table) || 6+count*12 > len(table) {
		return nil
	}
	var out []string
	for i := 0; i < count; i++ {
		rec := table[6+i*12 : 6+(i+1)*12]
		platformID := binary.BigEndian.Uint16(rec[0:2])
		nameID := binary.BigEndian.Uint16(rec[6:8])
		strLen := int(binary.BigEndian.Uint16(rec[8:10]))
		strOff := storageOff + int(binary.BigEndian.Uint16(rec[10:12]))
		if nameID != 1 && nameID != 16 {
			continue
		}
		if strOff+strLen > len(table) || strLen <= 0 {
			continue
		}
		raw := table[strOff : strOff+strLen]
		switch platformID {
		case 0, 3: // Unicode / Windows UTF-16BE
			if len(raw)%2 == 0 {
				u16 := make([]uint16, len(raw)/2)
				for j := range u16 {
					u16[j] = binary.BigEndian.Uint16(raw[j*2 : j*2+2])
				}
				if s := strings.TrimSpace(string(utf16.Decode(u16))); s != "" {
					out = append(out, s)
				}
			}
		case 1: // Macintosh Roman / ASCII
			if s := strings.TrimSpace(string(raw)); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func (f *FontsState) ensureFamilyIndex() map[string][]FontFile {
	f.mu.Lock()
	idx := f.familyIndex
	f.mu.Unlock()
	if idx != nil {
		return idx
	}

	all := f.listAll()
	built := make(map[string][]FontFile)
	for _, ff := range all {
		for _, fam := range extractOpenTypeFamilyNames(ff.Path) {
			key := strings.ToLower(strings.TrimSpace(fam))
			if key != "" {
				built[key] = append(built[key], ff)
			}
		}
	}

	f.mu.Lock()
	if f.familyIndex == nil {
		f.familyIndex = built
	}
	res := f.familyIndex
	f.mu.Unlock()
	return res
}

func (f *FontsState) handleFamilyFontFiles(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Family string `json:"family"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	family := strings.TrimSpace(args.Family)
	if family == "" {
		return []FontFile{}, nil
	}

	seen := make(map[string]FontFile)
	// 1. OS-native family query (CoreText CTFontDescriptor on macOS, matching desktop/src/fonts/macos.rs)
	for _, p := range platformFamilyFontPaths(family) {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			seen[p] = FontFile{Path: p, Size: uint64(info.Size())}
		}
	}
	// 2. OpenType 'name' table family lookup across scanned system font files
	idx := f.ensureFamilyIndex()
	for _, ff := range idx[strings.ToLower(family)] {
		seen[ff.Path] = ff
	}

	matches := make([]FontFile, 0, len(seen))
	f.mu.Lock()
	for p, ff := range seen {
		f.listed[p] = true
		matches = append(matches, ff)
	}
	f.mu.Unlock()
	sort.Slice(matches, func(i, j int) bool { return matches[i].Path < matches[j].Path })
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

// StartWatcher monitors user/system font folders and emits "fonts:changed" after directory changes.
func (f *FontsState) StartWatcher(ctx context.Context, app core.App) {
	f.mu.Lock()
	f.app = app
	f.mu.Unlock()

	go func() {
		watchDirs := systemFontDirs()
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
					f.familyIndex = nil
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
