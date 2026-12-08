package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/choism4/gouri/pkg/ipc"
)

type PendingOpenFile struct {
	Path     string  `json:"path"`
	Node     *string `json:"node,omitempty"`
	DeepLink bool    `json:"deepLink"`
}

type CloudLink struct {
	Kind    string  `json:"kind"`
	ID      string  `json:"id"`
	Server  string  `json:"server"`
	Secret  *string `json:"secret"`
	Version *string `json:"version"`
}

type OAuthCallback struct {
	Provider string `json:"provider"`
	Query    string `json:"query"`
}

type LaunchState struct {
	mu           sync.Mutex
	pendingOpen  []PendingOpenFile
	pendingRooms []string
	pendingCloud []CloudLink
	app          AppHost
	grants       *FileGrantsState
}

func NewLaunchState(grants *FileGrantsState) *LaunchState {
	return &LaunchState{grants: grants}
}

func (l *LaunchState) SetApp(app AppHost) {
	l.mu.Lock()
	l.app = app
	l.mu.Unlock()
}

func (l *LaunchState) RegisterHandlers(r *ipc.Router) {
	r.Bind("take_pending_open", l.handleTakePendingOpen)
	r.Bind("take_pending_rooms", l.handleTakePendingRooms)
	r.Bind("take_pending_cloud_links", l.handleTakePendingCloudLinks)
	r.Bind("path_matches_suffix", l.handlePathMatchesSuffix)
}

func (l *LaunchState) handleTakePendingOpen(_ context.Context, _ json.RawMessage) (any, error) {
	l.mu.Lock()
	out := l.pendingOpen
	l.pendingOpen = nil
	l.mu.Unlock()
	if out == nil {
		return []PendingOpenFile{}, nil
	}
	return out, nil
}

func (l *LaunchState) handleTakePendingRooms(_ context.Context, _ json.RawMessage) (any, error) {
	l.mu.Lock()
	out := l.pendingRooms
	l.pendingRooms = nil
	l.mu.Unlock()
	if out == nil {
		return []string{}, nil
	}
	return out, nil
}

func (l *LaunchState) handleTakePendingCloudLinks(_ context.Context, _ json.RawMessage) (any, error) {
	l.mu.Lock()
	out := l.pendingCloud
	l.pendingCloud = nil
	l.mu.Unlock()
	if out == nil {
		return []CloudLink{}, nil
	}
	return out, nil
}

func (l *LaunchState) QueueOpenPaths(paths []string) {
	if len(paths) == 0 {
		return
	}
	files := make([]PendingOpenFile, 0, len(paths))
	for _, p := range paths {
		if l.grants != nil {
			l.grants.Allow(p)
		}
		files = append(files, PendingOpenFile{Path: p, DeepLink: false})
	}
	l.mu.Lock()
	l.pendingOpen = append(l.pendingOpen, files...)
	app := l.app
	l.mu.Unlock()
	if app != nil {
		_ = app.Emit("open-associated-files", nil)
		_ = app.FocusWindow("main")
	}
}

func (l *LaunchState) HandleOpenURLs(rawURLs []string) {
	var filePaths []string
	var dlFiles []PendingOpenFile
	var rooms []string
	var clouds []CloudLink

	for _, raw := range rawURLs {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if u.Scheme == "file" {
			if p := u.Path; p != "" && isAssociatedDocPath(p) {
				filePaths = append(filePaths, p)
			}
			continue
		}
		if u.Scheme != "openpencil" {
			continue
		}
		switch u.Host {
		case "open":
			if f, node, err := parseOpenDeepLink(u); err == nil {
				dlFiles = append(dlFiles, PendingOpenFile{Path: f, Node: node, DeepLink: true})
			}
		case "join":
			if room := u.Query().Get("room"); isRoomID(room) {
				rooms = append(rooms, room)
			}
		case "cloud":
			if cl, ok := parseCloudDeepLink(u); ok {
				clouds = append(clouds, cl)
			}
		case "oauth":
			if cb, ok := parseOAuthDeepLink(u); ok {
				l.mu.Lock()
				app := l.app
				l.mu.Unlock()
				if app != nil {
					_ = app.Emit("oauth-callback", cb)
					_ = app.FocusWindow("main")
				}
			}
		}
	}

	if len(filePaths) > 0 {
		l.QueueOpenPaths(filePaths)
	}
	if len(dlFiles) > 0 {
		l.mu.Lock()
		l.pendingOpen = append(l.pendingOpen, dlFiles...)
		app := l.app
		l.mu.Unlock()
		if app != nil {
			_ = app.Emit("open-associated-files", nil)
		}
	}
	if len(rooms) > 0 {
		l.mu.Lock()
		l.pendingRooms = append(l.pendingRooms, rooms...)
		app := l.app
		l.mu.Unlock()
		if app != nil {
			_ = app.Emit("open-room-links", nil)
		}
	}
	if len(clouds) > 0 {
		l.mu.Lock()
		l.pendingCloud = append(l.pendingCloud, clouds...)
		app := l.app
		l.mu.Unlock()
		if app != nil {
			_ = app.Emit("open-cloud-links", nil)
		}
	}
}

func isAssociatedDocPath(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	switch ext {
	case ".pen", ".sketch", ".fig", ".jam", ".deck", ".drawio", ".dio", ".mmd", ".mermaid":
		return true
	default:
		return false
	}
}

func isRoomID(room string) bool {
	if len(room) != 32 {
		return false
	}
	for i := 0; i < len(room); i++ {
		c := room[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func isUUID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := v[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isHexSecret(v string) bool {
	if len(v) < 32 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseOpenDeepLink(u *url.URL) (string, *string, error) {
	file := u.Query().Get("file")
	if file == "" {
		return "", nil, errors.New("missing file")
	}
	if strings.HasPrefix(file, "/") || strings.HasPrefix(file, `\`) || (len(file) > 1 && file[1] == ':') {
		return "", nil, errors.New("absolute path")
	}
	for _, seg := range strings.FieldsFunc(file, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." || seg == "." {
			return "", nil, errors.New("parent segment")
		}
	}
	lower := strings.ToLower(file)
	if !strings.HasSuffix(lower, ".pen") && !strings.HasSuffix(lower, ".fig") {
		return "", nil, errors.New("bad extension")
	}
	var node *string
	if n := u.Query().Get("node"); n != "" {
		node = &n
	}
	return file, node, nil
}

func parseOAuthDeepLink(u *url.URL) (OAuthCallback, bool) {
	if u.Host != "oauth" {
		return OAuthCallback{}, false
	}
	provider := strings.TrimPrefix(u.Path, "/")
	if provider == "" {
		return OAuthCallback{}, false
	}
	for i := 0; i < len(provider); i++ {
		if provider[i] < 'a' || provider[i] > 'z' {
			return OAuthCallback{}, false
		}
	}
	q := ""
	if u.RawQuery != "" {
		q = "?" + u.RawQuery
	}
	return OAuthCallback{Provider: provider, Query: q}, true
}

func parseCloudDeepLink(u *url.URL) (CloudLink, bool) {
	if u.Path != "" && u.Path != "/" {
		return CloudLink{}, false
	}
	rawLink := u.Query().Get("url")
	link, err := url.Parse(rawLink)
	if err != nil || (link.Scheme != "http" && link.Scheme != "https") || link.Host == "" || link.User != nil || link.Fragment != "" {
		return CloudLink{}, false
	}
	parts := strings.Split(strings.TrimPrefix(link.Path, "/"), "/")
	if len(parts) < 2 {
		return CloudLink{}, false
	}
	kind := parts[0]
	if kind != "invitations" && kind != "share" && kind != "community" {
		return CloudLink{}, false
	}
	id := parts[1]
	if !isUUID(id) {
		return CloudLink{}, false
	}
	server := link.Scheme + "://" + link.Host
	if kind == "community" {
		if len(parts) != 3 || parts[2] != "open" || u.Fragment != "" {
			return CloudLink{}, false
		}
		var ver *string
		if link.RawQuery != "" {
			vals, err := url.ParseQuery(link.RawQuery)
			if err != nil || len(vals) != 1 || len(vals["version"]) != 1 || !isUUID(vals["version"][0]) {
				return CloudLink{}, false
			}
			v := vals["version"][0]
			ver = &v
		}
		return CloudLink{Kind: kind, ID: id, Server: server, Version: ver}, true
	}
	if len(parts) != 2 || link.RawQuery != "" {
		return CloudLink{}, false
	}
	if !isHexSecret(u.Fragment) {
		return CloudLink{}, false
	}
	sec := u.Fragment
	return CloudLink{Kind: kind, ID: id, Server: server, Secret: &sec}, true
}

func (l *LaunchState) handlePathMatchesSuffix(_ context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		Candidate string `json:"candidate"`
		Suffix    string `json:"suffix"`
	}
	if err := json.Unmarshal(payload, &args); err != nil {
		return false, err
	}
	return pathMatchesSuffix(args.Candidate, args.Suffix), nil
}

func pathMatchesSuffix(candidate, suffix string) bool {
	canonical, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		canonical = candidate
	}
	return pathEndsWithSegments(canonical, suffix) || pathEndsWithSegments(candidate, suffix)
}

func pathEndsWithSegments(candidate, suffix string) bool {
	if suffix == "" || strings.HasPrefix(suffix, "/") || strings.HasPrefix(suffix, `\`) || filepath.IsAbs(suffix) {
		return false
	}
	wanted := splitSegments(suffix)
	if len(wanted) == 0 {
		return false
	}
	for _, seg := range wanted {
		if seg == "." || seg == ".." {
			return false
		}
	}
	actual := splitSegments(candidate)
	if len(actual) < len(wanted) {
		return false
	}
	tail := actual[len(actual)-len(wanted):]
	for i := range wanted {
		if !segmentEqual(tail[i], wanted[i]) {
			return false
		}
	}
	return true
}

func splitSegments(p string) []string {
	raw := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg != "" {
			out = append(out, seg)
		}
	}
	return out
}

func segmentEqual(a, b string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
