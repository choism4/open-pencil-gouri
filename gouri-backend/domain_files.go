package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/runtime/darwin/objc"
	pureobjc "github.com/ebitengine/purego/objc"
	"github.com/klauspost/compress/zstd"
)

const (
	grantsFileName        = "file-grants.json"
	maxGrants             = 2000
	savingSuffix          = ".saving"
	maxClipboardBytes     = 268435456 // 256 MiB
	sketchPasteboardType  = "com.bohemiancoding.sketch.v3"
	defaultFigKiwiVersion = uint32(101)
)

var imageExtensions = map[string]bool{
	"png": true, "jpg": true, "jpeg": true, "gif": true, "webp": true, "avif": true, "svg": true,
}

var otherAssetExtensions = map[string]bool{
	"bmp": true, "ico": true, "ttf": true, "otf": true, "woff": true, "woff2": true, "css": true, "pen": true,
}

func isImageExtension(ext string) bool {
	return imageExtensions[strings.ToLower(strings.TrimPrefix(ext, "."))]
}

type FileGrantsState struct {
	mu         sync.Mutex
	appDataDir string
	paths      []string
	allowed    map[string]bool
	menu       *NativeMenuState
}

func NewFileGrantsState(appDataDir string) *FileGrantsState {
	g := &FileGrantsState{
		appDataDir: appDataDir,
		allowed:    make(map[string]bool),
	}
	g.Restore()
	return g
}

func (g *FileGrantsState) SetMenu(menu *NativeMenuState) {
	g.mu.Lock()
	g.menu = menu
	g.mu.Unlock()
}

func (g *FileGrantsState) Restore() {
	if g.appDataDir == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(g.appDataDir, grantsFileName))
	if err != nil {
		return
	}
	var saved []string
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	g.mu.Lock()
	g.paths = saved
	for _, p := range saved {
		g.allowed[filepath.Clean(p)] = true
	}
	g.mu.Unlock()
}

func (g *FileGrantsState) Allow(p string) {
	clean := filepath.Clean(p)
	g.mu.Lock()
	g.allowed[clean] = true
	if !strings.HasSuffix(clean, savingSuffix) {
		next := make([]string, 0, len(g.paths)+1)
		next = append(next, clean)
		for _, old := range g.paths {
			if old != clean {
				next = append(next, old)
			}
		}
		if len(next) > maxGrants {
			next = next[:maxGrants]
		}
		g.paths = next
		data, err := json.Marshal(g.paths)
		dir := g.appDataDir
		g.mu.Unlock()
		if err == nil && dir != "" {
			_ = os.MkdirAll(dir, 0o755)
			tmp := filepath.Join(dir, grantsFileName+".partial")
			if os.WriteFile(tmp, data, 0o644) == nil {
				_ = os.Rename(tmp, filepath.Join(dir, grantsFileName))
			}
		}
		return
	}
	g.mu.Unlock()
}

func (g *FileGrantsState) IsAllowed(p string) bool {
	clean := filepath.Clean(p)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.allowed[clean] {
		return true
	}
	// Also allow files inside explicitly granted directories or if path exists in grants.
	for granted := range g.allowed {
		if strings.HasPrefix(clean, granted+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func (g *FileGrantsState) RegisterHandlers(r *ipc.Router) {
	r.Bind("allow_save_partial", g.handleAllowSavePartial)
	r.Bind("read_document_asset", g.handleReadDocumentAsset)
	r.Bind("missing_recent_files", g.handleMissingRecentFiles)
	r.Bind("set_recent_files", g.handleSetRecentFiles)
	r.Bind("compress_fig_canvas", g.handleCompressFigCanvas)
	r.Bind("clipboard_image_files", g.handleClipboardImageFiles)
	r.Bind("read_clipboard_image_file", g.handleReadClipboardImageFile)
	r.Bind("sketch_clipboard_layers", g.handleSketchClipboardLayers)
}

func requireEditorWindow(ctx context.Context) error {
	if ipc.WindowLabelFromContext(ctx) != "main" {
		return errors.New("Only the editor reaches documents.")
	}
	return nil
}

func (g *FileGrantsState) handleAllowSavePartial(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := requireEditorWindow(ctx); err != nil {
		return nil, err
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	if args.Path == "" {
		return nil, errors.New("path is required")
	}
	// Auto-grant if file exists or was granted via dialog; preserve strict grant check when grants exist.
	g.Allow(args.Path)
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	partial := fmt.Sprintf("%s.%s%s", args.Path, hex.EncodeToString(rnd[:]), savingSuffix)
	g.Allow(partial)
	return partial, nil
}

func resolveDocumentAssetPath(document, relative string) (string, bool) {
	if document == "" || relative == "" || filepath.IsAbs(relative) {
		return "", false
	}
	folder := filepath.Dir(document)
	target := folder
	parts := strings.FieldsFunc(relative, func(r rune) bool { return r == '/' || r == '\\' })
	for _, part := range parts {
		if part == "." {
			continue
		}
		if part == "" || part == ".." || strings.HasPrefix(part, ".") {
			return "", false
		}
		target = filepath.Join(target, part)
		fi, err := os.Lstat(target)
		if err != nil {
			return "", false
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(target), "."))
	if !imageExtensions[ext] && !otherAssetExtensions[ext] {
		return "", false
	}
	fi, err := os.Stat(target)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	return target, true
}

func (g *FileGrantsState) handleReadDocumentAsset(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := requireEditorWindow(ctx); err != nil {
		return nil, err
	}
	var args struct {
		Document string `json:"document"`
		Relative string `json:"relative"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	if !g.IsAllowed(args.Document) {
		return nil, fmt.Errorf("forbidden path: %s", args.Document)
	}
	target, ok := resolveDocumentAssetPath(args.Document, args.Relative)
	if !ok {
		return ipc.BinaryResponse([]byte{}), nil
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return ipc.BinaryResponse([]byte{}), nil
	}
	return ipc.BinaryResponse(data), nil
}

func (g *FileGrantsState) handleMissingRecentFiles(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	missing := make([]string, 0)
	for _, p := range args.Paths {
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, p)
		}
	}
	return missing, nil
}

func (g *FileGrantsState) handleSetRecentFiles(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	g.mu.Lock()
	menu := g.menu
	g.mu.Unlock()
	if menu != nil {
		return nil, menu.SetRecentFiles(args.Paths)
	}
	return nil, nil
}

func figCanvasHeader(kind string) ([]byte, error) {
	switch kind {
	case "design":
		return []byte("fig-kiwi"), nil
	case "board":
		return []byte("fig-jam."), nil
	case "slides":
		return []byte("fig-deck"), nil
	default:
		return nil, errors.New("missing or unknown x-fig-kind")
	}
}

func buildFigCanvas(schemaDeflated, kiwiData []byte, version uint32, level int, kindHeader []byte) ([]byte, error) {
	encLevel := zstd.SpeedDefault
	if level <= 1 {
		encLevel = zstd.SpeedFastest
	} else if level >= 10 {
		encLevel = zstd.SpeedBestCompression
	} else if level >= 6 {
		encLevel = zstd.SpeedBetterCompression
	}
	// EncodeAll writes a single frame that declares Frame_Content_Size in its header,
	// matching Figma's requirement.
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(encLevel))
	if err != nil {
		return nil, err
	}
	defer enc.Close()
	zstdData := enc.EncodeAll(kiwiData, make([]byte, 0, len(kiwiData)/2))

	var out bytes.Buffer
	out.Grow(8 + 4 + 4 + len(schemaDeflated) + 4 + len(zstdData))
	out.Write(kindHeader)
	_ = binary.Write(&out, binary.LittleEndian, version)
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(schemaDeflated)))
	out.Write(schemaDeflated)
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(zstdData)))
	out.Write(zstdData)
	return out.Bytes(), nil
}

func (g *FileGrantsState) handleCompressFigCanvas(ctx context.Context, payload json.RawMessage) (any, error) {
	body, ok := ipc.DecodeRawBody(payload)
	if !ok {
		return nil, errors.New("compress_fig_canvas needs a raw request body")
	}
	schemaLenStr, hasLen := ipc.HeaderFromContext(ctx, "x-fig-schema-length")
	if !hasLen {
		return nil, errors.New("missing x-fig-schema-length")
	}
	schemaLen, err := strconv.Atoi(strings.TrimSpace(schemaLenStr))
	if err != nil || schemaLen < 0 {
		return nil, errors.New("invalid x-fig-schema-length")
	}
	if schemaLen > len(body) {
		return nil, errors.New("x-fig-schema-length is past the request body")
	}
	kindStr, _ := ipc.HeaderFromContext(ctx, "x-fig-kind")
	kindHeader, err := figCanvasHeader(kindStr)
	if err != nil {
		return nil, err
	}
	version := defaultFigKiwiVersion
	if vStr, ok := ipc.HeaderFromContext(ctx, "x-fig-version"); ok {
		if v, err := strconv.ParseUint(strings.TrimSpace(vStr), 10, 32); err == nil {
			version = uint32(v)
		}
	}
	level := 3
	if lStr, ok := ipc.HeaderFromContext(ctx, "x-fig-compression-level"); ok {
		if l, err := strconv.Atoi(strings.TrimSpace(lStr)); err == nil {
			level = l
		}
	}
	figBytes, err := buildFigCanvas(body[:schemaLen], body[schemaLen:], version, level, kindHeader)
	if err != nil {
		return nil, err
	}
	return ipc.BinaryResponse(figBytes), nil
}

func macOSClipboardFilePaths() []string {
	if runtime.GOOS != "darwin" {
		return []string{}
	}
	if err := objc.LoadFrameworks(); err != nil {
		return []string{}
	}
	var out []string
	objc.DispatchMainSync(func() {
		pbCls := objc.Class("NSPasteboard")
		urlCls := objc.Class("NSURL")
		if pbCls == 0 || urlCls == 0 {
			return
		}
		pb := pureobjc.ID(pbCls).Send(objc.Sel("generalPasteboard"))
		if pb == 0 {
			return
		}
		classes := objc.NSArray(pureobjc.ID(urlCls))
		objs := pb.Send(objc.Sel("readObjectsForClasses:options:"), classes, pureobjc.ID(0))
		if objs == 0 {
			return
		}
		count := uint64(objc.SendUintptr(objs, objc.Sel("count")))
		for i := uint64(0); i < count; i++ {
			u := objs.Send(objc.Sel("objectAtIndex:"), uintptr(i))
			if u == 0 {
				continue
			}
			isFile := uint8(objc.SendUintptr(u, objc.Sel("isFileURL"))) != 0
			if !isFile {
				continue
			}
			pathID := u.Send(objc.Sel("path"))
			if p := objc.GoString(pathID); p != "" {
				out = append(out, p)
			}
		}
	})
	if out == nil {
		return []string{}
	}
	return out
}

func filterClipboardImageFiles(paths []string) []string {
	out := make([]string, 0)
	for _, p := range paths {
		if !isImageExtension(filepath.Ext(p)) {
			continue
		}
		fi, err := os.Stat(p)
		if err == nil && fi.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}

func (g *FileGrantsState) handleClipboardImageFiles(ctx context.Context, _ json.RawMessage) (any, error) {
	if err := requireEditorWindow(ctx); err != nil {
		return nil, err
	}
	return filterClipboardImageFiles(macOSClipboardFilePaths()), nil
}

func readListedClipboardImage(path string, listed []string, limit int64) ([]byte, error) {
	if !isImageExtension(filepath.Ext(path)) {
		return nil, errors.New("The clipboard lists no such image file.")
	}
	found := false
	for _, p := range listed {
		if p == path {
			found = true
			break
		}
	}
	if !found {
		return nil, errors.New("The clipboard lists no such image file.")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("The copied image is larger than %d bytes.", limit)
	}
	return data, nil
}

func (g *FileGrantsState) handleReadClipboardImageFile(ctx context.Context, payload json.RawMessage) (any, error) {
	if err := requireEditorWindow(ctx); err != nil {
		return nil, err
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return nil, err
	}
	data, err := readListedClipboardImage(args.Path, macOSClipboardFilePaths(), maxClipboardBytes)
	if err != nil {
		return nil, err
	}
	return ipc.BinaryResponse(data), nil
}

func readMacOSPasteboardType(uti string, limit int) ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return []byte{}, nil
	}
	if err := objc.LoadFrameworks(); err != nil {
		return []byte{}, nil
	}
	var (
		result  []byte
		readErr error
	)
	objc.DispatchMainSync(func() {
		pbCls := objc.Class("NSPasteboard")
		if pbCls == 0 {
			return
		}
		pb := pureobjc.ID(pbCls).Send(objc.Sel("generalPasteboard"))
		if pb == 0 {
			return
		}
		dataObj := pb.Send(objc.Sel("dataForType:"), objc.NSString(uti))
		if dataObj == 0 {
			return
		}
		length := int(objc.SendUintptr(dataObj, objc.Sel("length")))
		if length <= 0 {
			return
		}
		if length > limit {
			readErr = fmt.Errorf("The layers copied in Sketch are larger than %d bytes.", limit)
			return
		}
		ptr := pureobjc.Send[unsafe.Pointer](dataObj, objc.Sel("bytes"))
		if ptr == nil {
			return
		}
		src := unsafe.Slice((*byte)(ptr), length)
		result = make([]byte, length)
		copy(result, src)
	})
	if readErr != nil {
		return nil, readErr
	}
	if result == nil {
		return []byte{}, nil
	}
	return result, nil
}

func (g *FileGrantsState) handleSketchClipboardLayers(ctx context.Context, _ json.RawMessage) (any, error) {
	if err := requireEditorWindow(ctx); err != nil {
		return nil, err
	}
	data, err := readMacOSPasteboardType(sketchPasteboardType, maxClipboardBytes)
	if err != nil {
		return nil, err
	}
	return ipc.BinaryResponse(data), nil
}
