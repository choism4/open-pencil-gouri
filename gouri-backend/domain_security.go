package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/plugin"
)

// DefaultAllowedOrigins lists the trusted origins permitted to invoke IPC commands.
var DefaultAllowedOrigins = []string{
	"gouri://localhost",
	"http://localhost:*",
	"http://127.0.0.1:*",
}

// BuildOpenPencilIPCPolicy builds per-window fail-closed IPC capability rules
// matching desktop/capabilities/{default,permission,updater}.json.
func BuildOpenPencilIPCPolicy(allowedOrigins []string) *ipc.IPCPolicy {
	origins := append([]string(nil), allowedOrigins...)
	return &ipc.IPCPolicy{
		DefaultDeny: true,
		Rules: []ipc.CapabilityRule{
			{
				ID:                "permission",
				Windows:           []string{permissionWindowLabel},
				AllowedOrigins:    origins,
				AllowGlobalBridge: true,
				AllowedCommands: []string{
					"permission_questions",
					"permission_answer",
					"plugin:event|*",
					"plugin:app|*",
					"plugin:window|close",
					"plugin:window|destroy",
					"plugin:window|set_size",
					"plugin:window|show",
					"plugin:window|hide",
					"plugin:window|set_focus",
					"plugin:window|unminimize",
					"plugin:window|is_visible",
					"plugin:window|set_close_listener",
					"plugin:window|set_title",
					"plugin:window|outer_size",
					"plugin:window|inner_size",
					"plugin:window|scale_factor",
					"plugin:window|center",
				},
			},
			{
				ID:                "updater",
				Windows:           []string{updaterLabel},
				AllowedOrigins:    origins,
				AllowGlobalBridge: true,
				AllowedCommands: []string{
					"check_for_update",
					"plugin:updater|*",
					"plugin:opener|*",
					"plugin:process|relaunch",
					"plugin:process|exit",
					"plugin:event|*",
					"plugin:app|*",
					"plugin:window|close",
					"plugin:window|destroy",
					"plugin:window|exists",
					"plugin:window|set_close_listener",
					"plugin:window|show",
					"plugin:window|hide",
					"plugin:window|set_focus",
					"plugin:window|is_visible",
					"plugin:window|set_title",
				},
			},
			{
				ID:                "default",
				Windows:           []string{core.DefaultWindowLabel},
				AllowedOrigins:    origins,
				AllowGlobalBridge: true,
				AllowedCommands:   []string{"*"},
				DeniedCommands: []string{
					"permission_questions",
					"permission_answer",
				},
			},
		},
	}
}

func makeAppBaseDirResolver(appDataDir string) plugin.BaseDirResolver {
	return func(dir plugin.BaseDirectory) (string, error) {
		switch dir {
		case plugin.BaseDirAppData, plugin.BaseDirAppLocalData, plugin.BaseDirAppConfig:
			return appDataDir, nil
		case plugin.BaseDirAppCache:
			return filepath.Join(appDataDir, "cache"), nil
		case plugin.BaseDirAppLog:
			return filepath.Join(appDataDir, "logs"), nil
		case plugin.BaseDirHome:
			return os.UserHomeDir()
		case plugin.BaseDirTemp:
			return os.TempDir(), nil
		case plugin.BaseDirConfig:
			return os.UserConfigDir()
		case plugin.BaseDirCache:
			return os.UserCacheDir()
		case plugin.BaseDirData, plugin.BaseDirLocalData:
			return os.UserConfigDir()
		case plugin.BaseDirDocument:
			return homeSubdir("Documents")
		case plugin.BaseDirDownload:
			return homeSubdir("Downloads")
		case plugin.BaseDirDesktop:
			return homeSubdir("Desktop")
		case plugin.BaseDirPicture:
			return homeSubdir("Pictures")
		case plugin.BaseDirVideo:
			return homeSubdir("Movies")
		case plugin.BaseDirAudio:
			return homeSubdir("Music")
		case plugin.BaseDirPublic:
			return homeSubdir("Public")
		case plugin.BaseDirExecutable:
			exe, err := os.Executable()
			if err != nil {
				return "", err
			}
			return filepath.Dir(exe), nil
		default:
			return "", fmt.Errorf("%s: unsupported baseDir %d", plugin.ErrCodeInvalidArgs, dir)
		}
	}
}

func homeSubdir(sub string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, sub), nil
}

func resolvePathSafe(raw string, baseDir *plugin.BaseDirectory, resolver plugin.BaseDirResolver) (string, error) {
	target := raw
	if baseDir != nil && *baseDir != 0 {
		base, err := resolver(*baseDir)
		if err != nil {
			return "", err
		}
		target = filepath.Join(base, raw)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	return resolveDeepestSymlink(abs), nil
}

func resolveDeepestSymlink(absPath string) string {
	clean := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
	}
	return clean
}

func isWithinDirOrExact(target, root string) bool {
	if root == "" || target == "" {
		return false
	}
	resolvedRoot := resolveDeepestSymlink(root)
	if target == resolvedRoot {
		return true
	}
	rel, err := filepath.Rel(resolvedRoot, target)
	if err != nil || rel == "" || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type fsSandboxGuard struct {
	staticDirs   []string
	staticFiles  []string
	deniedDirs   []string
	mcpSecrets   []string
	hostProcs    bool
	grants       *FileGrantsState
	resolver     plugin.BaseDirResolver
	staticRouter *ipc.Router
	grantRouter  *ipc.Router
}

func newFSSandboxGuard(appDataDir string, grants *FileGrantsState, caps DesktopCapabilities) *fsSandboxGuard {
	resolver := makeAppBaseDirResolver(appDataDir)
	cacheDir := filepath.Join(appDataDir, "cache")
	staticDirs := []string{cacheDir}
	var staticFiles []string

	home, _ := os.UserHomeDir()
	userCfg, _ := os.UserConfigDir()
	docDir, _ := homeSubdir("Documents")

	if home != "" {
		staticDirs = append(staticDirs, filepath.Join(home, ".pi", "agent"))
	}

	var mcpDiscovery []string
	if home != "" {
		mcpDiscovery = append(mcpDiscovery,
			filepath.Join(home, "Library", "Application Support", "OpenPencil", "mcp.json"),
			filepath.Join(home, ".openpencil", "mcp.json"),
		)
	}
	if userCfg != "" {
		mcpDiscovery = append(mcpDiscovery, filepath.Join(userCfg, "OpenPencil", "mcp.json"))
	}
	if xdgRuntime := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdgRuntime != "" {
		mcpDiscovery = append(mcpDiscovery, filepath.Join(xdgRuntime, "openpencil", "mcp.json"))
	}
	if !caps.HostProcesses {
		staticFiles = append(staticFiles, mcpDiscovery...)
	}

	deniedDirs := []string{
		"/usr/local",
		"/opt/homebrew",
		"/opt/local",
		"/home/linuxbrew",
	}
	if home != "" {
		deniedDirs = append(deniedDirs,
			filepath.Join(home, ".ssh"),
			filepath.Join(home, "Library", "LaunchAgents"),
			filepath.Join(home, "bin"),
			filepath.Join(home, "n"),
		)
	}
	if userCfg != "" {
		deniedDirs = append(deniedDirs,
			filepath.Join(userCfg, "npm"),
			filepath.Join(userCfg, "nvm"),
			filepath.Join(userCfg, "fnm"),
			filepath.Join(userCfg, "Volta"),
			filepath.Join(userCfg, "Programs"),
			filepath.Join(userCfg, "agy"),
			filepath.Join(userCfg, "Microsoft", "Windows", "Start Menu", "Programs", "Startup"),
			filepath.Join(userCfg, "Microsoft", "WindowsApps"),
		)
	}
	if docDir != "" {
		deniedDirs = append(deniedDirs,
			filepath.Join(docDir, "PowerShell"),
			filepath.Join(docDir, "WindowsPowerShell"),
		)
	}

	return &fsSandboxGuard{
		staticDirs:   staticDirs,
		staticFiles:  staticFiles,
		deniedDirs:   deniedDirs,
		mcpSecrets:   mcpDiscovery,
		hostProcs:    caps.HostProcesses,
		grants:       grants,
		resolver:     resolver,
		staticRouter: ipc.NewRouter(),
		grantRouter:  ipc.NewRouter(),
	}
}

func isMCPSecretPath(resolved string, mcpSecrets []string) bool {
	base := filepath.Base(resolved)
	dir := filepath.Dir(resolved)
	isMCPFile := base == "mcp.json" || (strings.HasPrefix(base, "mcp-") && strings.HasSuffix(base, ".json"))
	if !isMCPFile {
		return false
	}
	for _, known := range mcpSecrets {
		if resolveDeepestSymlink(filepath.Dir(known)) == dir {
			return true
		}
	}
	return false
}

func (g *fsSandboxGuard) isDenied(resolved string, isReadOnly bool) bool {
	for _, d := range g.deniedDirs {
		if isWithinDirOrExact(resolved, d) {
			return true
		}
	}
	if isMCPSecretPath(resolved, g.mcpSecrets) {
		if !isReadOnly || g.hostProcs {
			return true
		}
	}
	return false
}

func (g *fsSandboxGuard) isStaticAllowed(resolved string) bool {
	for _, d := range g.staticDirs {
		if isWithinDirOrExact(resolved, d) {
			return true
		}
	}
	for _, f := range g.staticFiles {
		if resolved == resolveDeepestSymlink(f) {
			return true
		}
	}
	return false
}

func (g *fsSandboxGuard) authorizePath(raw string, baseDir *plugin.BaseDirectory, isReadOnly bool) (staticOK bool, grantedOK bool, resolved string, err error) {
	resolved, err = resolvePathSafe(raw, baseDir, g.resolver)
	if err != nil {
		return false, false, "", fmt.Errorf("%s: %v", plugin.ErrCodeInvalidArgs, err)
	}
	if g.isDenied(resolved, isReadOnly) {
		return false, false, resolved, fmt.Errorf("%s: path %q is denied by filesystem capability policy", plugin.ErrCodePermissionDenied, raw)
	}
	if g.isStaticAllowed(resolved) {
		return true, false, resolved, nil
	}
	if g.grants != nil && g.grants.IsAllowed(resolved) {
		return false, true, resolved, nil
	}
	return false, false, resolved, fmt.Errorf("%s: path %q has no filesystem grant", plugin.ErrCodePermissionDenied, raw)
}

func invokeSubRouter(r *ipc.Router, ctx context.Context, cmd string, payload json.RawMessage) (any, error) {
	resp := r.Handle(ctx, core.InvokeRequest{
		ID:   "fs-guard",
		Cmd:  cmd,
		Args: payload,
	})
	if resp.Error != "" {
		return nil, fmt.Errorf("%s", resp.Error)
	}
	return resp.Data, nil
}

func RegisterScopedFSAndDialog(router *ipc.Router, app core.App, appDataDir string, grants *FileGrantsState, caps DesktopCapabilities) error {
	guard := newFSSandboxGuard(appDataDir, grants, caps)

	fsStatic := plugin.NewFSPlugin(
		plugin.WithFSAllowedDirs(guard.staticDirs...),
		plugin.WithFSBaseDirResolver(guard.resolver),
	)
	if app != nil {
		_ = fsStatic.Register(app)
	}
	if err := fsStatic.RegisterOnRouter(guard.staticRouter); err != nil {
		return err
	}

	fsGranted := plugin.NewFSPlugin(
		plugin.WithFSBaseDirResolver(guard.resolver),
	)
	if app != nil {
		_ = fsGranted.Register(app)
	}
	if err := fsGranted.RegisterOnRouter(guard.grantRouter); err != nil {
		return err
	}

	type singlePathReq struct {
		Path    string                `json:"path"`
		BaseDir *plugin.BaseDirectory `json:"baseDir,omitempty"`
	}
	parseSinglePath := func(payload json.RawMessage) (singlePathReq, error) {
		trimmed := bytes.TrimSpace(payload)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return singlePathReq{}, fmt.Errorf("%s: missing path", plugin.ErrCodeInvalidArgs)
		}
		if trimmed[0] == '"' {
			var p string
			if err := json.Unmarshal(trimmed, &p); err != nil {
				return singlePathReq{}, err
			}
			return singlePathReq{Path: p}, nil
		}
		var req singlePathReq
		if err := json.Unmarshal(trimmed, &req); err != nil {
			return singlePathReq{}, err
		}
		return req, nil
	}

	bindSinglePath := func(cmd string, isReadOnly bool, forceGrantRouter bool) {
		router.Bind(cmd, func(ctx context.Context, payload json.RawMessage) (any, error) {
			req, err := parseSinglePath(payload)
			if err != nil {
				return nil, err
			}
			staticOK, _, _, err := guard.authorizePath(req.Path, req.BaseDir, isReadOnly)
			if err != nil {
				return nil, err
			}
			if staticOK && !forceGrantRouter {
				return invokeSubRouter(guard.staticRouter, ctx, cmd, payload)
			}
			return invokeSubRouter(guard.grantRouter, ctx, cmd, payload)
		})
	}

	// Read-only single-path FS commands
	for _, cmd := range []string{
		plugin.CmdFSReadTextFile, "plugin:fs|read_text_file",
		plugin.CmdFSReadFile, "plugin:fs|read_file",
		plugin.CmdFSExists,
		plugin.CmdFSStat,
		plugin.CmdFSLstat,
		plugin.CmdFSReadDir, "plugin:fs|read_dir",
	} {
		bindSinglePath(cmd, true, false)
	}
	// Mutating / handle-opening single-path FS commands
	for _, cmd := range []string{
		plugin.CmdFSWriteTextFile, "plugin:fs|write_text_file",
		plugin.CmdFSWriteFile, "plugin:fs|write_file",
		plugin.CmdFSMkdir,
		plugin.CmdFSRemove,
	} {
		bindSinglePath(cmd, false, false)
	}
	// Open goes through grantRouter after authorization so handle RIDs stay on one FSPlugin instance.
	bindSinglePath(plugin.CmdFSOpen, false, true)
	for _, cmd := range []string{
		plugin.CmdFSRead, plugin.CmdFSWrite, plugin.CmdFSSeek, plugin.CmdFSFstat, plugin.CmdFSClose,
	} {
		c := cmd
		router.Bind(c, func(ctx context.Context, payload json.RawMessage) (any, error) {
			return invokeSubRouter(guard.grantRouter, ctx, c, payload)
		})
	}

	// Rename & copyFile check both source and destination paths.
	for _, cmd := range []string{plugin.CmdFSRename, plugin.CmdFSCopyFile, "plugin:fs|copy_file"} {
		c := cmd
		router.Bind(c, func(ctx context.Context, payload json.RawMessage) (any, error) {
			var args struct {
				OldPath         string                `json:"oldPath"`
				NewPath         string                `json:"newPath"`
				FromPath        string                `json:"fromPath"`
				ToPath          string                `json:"toPath"`
				OldPathBaseDir  *plugin.BaseDirectory `json:"oldPathBaseDir,omitempty"`
				NewPathBaseDir  *plugin.BaseDirectory `json:"newPathBaseDir,omitempty"`
				FromPathBaseDir *plugin.BaseDirectory `json:"fromPathBaseDir,omitempty"`
				ToPathBaseDir   *plugin.BaseDirectory `json:"toPathBaseDir,omitempty"`
			}
			if err := json.Unmarshal(payload, &args); err != nil {
				return nil, fmt.Errorf("%s: %v", plugin.ErrCodeInvalidArgs, err)
			}
			src, srcBase := args.OldPath, args.OldPathBaseDir
			dst, dstBase := args.NewPath, args.NewPathBaseDir
			if c != plugin.CmdFSRename {
				src, srcBase = args.FromPath, args.FromPathBaseDir
				dst, dstBase = args.ToPath, args.ToPathBaseDir
			}
			srcStatic, _, _, err := guard.authorizePath(src, srcBase, c != plugin.CmdFSRename)
			if err != nil {
				return nil, err
			}
			dstStatic, _, _, err := guard.authorizePath(dst, dstBase, false)
			if err != nil {
				return nil, err
			}
			if srcStatic && dstStatic {
				return invokeSubRouter(guard.staticRouter, ctx, c, payload)
			}
			return invokeSubRouter(guard.grantRouter, ctx, c, payload)
		})
	}

	// Watch / watchImmediate authorize every path in `paths`.
	for _, cmd := range []string{plugin.CmdFSWatch, plugin.CmdFSWatchImmediate, "plugin:fs|watchImmediate"} {
		c := cmd
		router.Bind(c, func(ctx context.Context, payload json.RawMessage) (any, error) {
			var args struct {
				Paths   []string              `json:"paths"`
				BaseDir *plugin.BaseDirectory `json:"baseDir,omitempty"`
			}
			if err := json.Unmarshal(payload, &args); err != nil {
				return nil, fmt.Errorf("%s: %v", plugin.ErrCodeInvalidArgs, err)
			}
			for _, p := range args.Paths {
				if _, _, _, err := guard.authorizePath(p, args.BaseDir, true); err != nil {
					return nil, err
				}
			}
			return invokeSubRouter(guard.grantRouter, ctx, c, payload)
		})
	}
	router.Bind(plugin.CmdFSUnwatch, func(ctx context.Context, payload json.RawMessage) (any, error) {
		return invokeSubRouter(guard.grantRouter, ctx, plugin.CmdFSUnwatch, payload)
	})

	// Dialog plugin: grant selected paths automatically, matching tauri-plugin-dialog + fs_scope.
	dialogRouter := ipc.NewRouter()
	if err := plugin.NewDialogPlugin().RegisterOnRouter(dialogRouter); err != nil {
		return err
	}
	for _, cmd := range []string{plugin.CmdDialogAsk, plugin.CmdDialogConfirm, plugin.CmdDialogMessage} {
		c := cmd
		router.Bind(c, func(ctx context.Context, payload json.RawMessage) (any, error) {
			return invokeSubRouter(dialogRouter, ctx, c, payload)
		})
	}
	router.Bind(plugin.CmdDialogOpen, func(ctx context.Context, payload json.RawMessage) (any, error) {
		res, err := invokeSubRouter(dialogRouter, ctx, plugin.CmdDialogOpen, payload)
		if err != nil || res == nil {
			return res, err
		}
		if grants != nil {
			switch v := res.(type) {
			case string:
				if v != "" {
					grants.Allow(v)
				}
			case []string:
				for _, p := range v {
					if p != "" {
						grants.Allow(p)
					}
				}
			case []any:
				for _, item := range v {
					if p, ok := item.(string); ok && p != "" {
						grants.Allow(p)
					}
				}
			}
		}
		return res, nil
	})
	router.Bind(plugin.CmdDialogSave, func(ctx context.Context, payload json.RawMessage) (any, error) {
		res, err := invokeSubRouter(dialogRouter, ctx, plugin.CmdDialogSave, payload)
		if err != nil || res == nil {
			return res, err
		}
		if grants != nil {
			if p, ok := res.(string); ok && p != "" {
				grants.Allow(p)
			}
		}
		return res, nil
	})

	return nil
}
