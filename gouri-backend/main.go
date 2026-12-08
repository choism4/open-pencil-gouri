package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/plugin"
	"github.com/choism4/gouri/pkg/plugin/deep_link"
	"github.com/choism4/gouri/pkg/plugin/menu"
	"github.com/choism4/gouri/pkg/plugin/notification"
	"github.com/choism4/gouri/pkg/plugin/updater"
	"github.com/choism4/gouri/pkg/runtime/darwin"
)

//go:embed gouri.conf.json
var configBytes []byte

//go:embed assets/updater.key.pub
var updaterPubKey string

type AppBackend struct {
	capabilities DesktopCapabilities
	appDataDir   string
	version      string

	system      *SystemState
	grants      *FileGrantsState
	launch      *LaunchState
	fonts       *FontsState
	icons       *SFSymbolsState
	menu        *NativeMenuState
	credentials *CredentialsState
	network     *NetworkState
	agents      *AgentsState
	host        *HostState
	updates     *UpdatesState
	updaterPlug *updater.Plugin
}

func resolveAppDataDir(identifier string) string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, identifier)
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func resolveDistFS() (fs.FS, error) {
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		// Packaged macOS .app bundle: Contents/MacOS/OpenPencil -> Contents/Resources/dist
		candidates = append(candidates, filepath.Clean(filepath.Join(exeDir, "..", "Resources", "dist")))
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "dist"),
			filepath.Clean(filepath.Join(wd, "..", "dist")),
		)
	}
	for _, dir := range candidates {
		if fi, err := os.Stat(filepath.Join(dir, "index.html")); err == nil && !fi.IsDir() {
			return os.DirFS(dir), nil
		}
	}
	return nil, fmt.Errorf("could not locate built frontend dist/ (checked %v)", candidates)
}

func osInternalsInitScript() string {
	b, _ := json.Marshal(plugin.OSInfo())
	return fmt.Sprintf("window.__TAURI_OS_PLUGIN_INTERNALS__ = %s;", string(b))
}

func NewAppBackend(cfg core.Config, appDataDir string) (*AppBackend, error) {
	caps := CapabilitiesFromEnv()
	if caps.HostProcesses {
		augmented := augmentSearchPath(os.Getenv("PATH"))
		_ = os.Setenv("PATH", augmented)
	}

	nativeMenu, err := NewNativeMenuState(caps)
	if err != nil {
		return nil, err
	}
	grants := NewFileGrantsState(appDataDir)
	grants.SetMenu(nativeMenu)
	launch := NewLaunchState(grants)
	agents := NewAgentsState(appDataDir)
	host := NewHostState(caps, agents)
	system := NewSystemState(appDataDir, cfg.Version)
	fonts := NewFontsState()
	icons := NewSFSymbolsState()
	creds := NewCredentialsState(nil)
	netState := NewNetworkState()

	var upPlug *updater.Plugin
	if caps.SelfUpdate {
		upPlug = updater.New(
			updater.WithCurrentVersion(cfg.Version),
			updater.WithPublicKey(strings.TrimSpace(updaterPubKey)),
			updater.WithEndpoints(stableFeedURL),
		)
	}
	updates := NewUpdatesState(caps, cfg.Version, updaterPubKey, upPlug)

	return &AppBackend{
		capabilities: caps,
		appDataDir:   appDataDir,
		version:      cfg.Version,
		system:       system,
		grants:       grants,
		launch:       launch,
		fonts:        fonts,
		icons:        icons,
		menu:         nativeMenu,
		credentials:  creds,
		network:      netState,
		agents:       agents,
		host:         host,
		updates:      updates,
		updaterPlug:  upPlug,
	}, nil
}

func (b *AppBackend) RegisterAll(router *ipc.Router, app core.App, cfg core.Config) error {
	// 1. Register all built-in Gouri v0.3.0 plugins (Zero-Cgo)
	if err := plugin.NewDialogPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	fsPlug := plugin.NewFSPlugin()
	if app != nil {
		_ = fsPlug.Register(app)
	}
	if err := fsPlug.RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewClipboardPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewShellPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewProcessPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewOSPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewPathPlugin(plugin.WithPathAppIdentifier(cfg.Identifier)).RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewAppPlugin(plugin.WithAppPluginConfig(cfg)).RegisterOnRouter(router); err != nil {
		return err
	}
	if ctrl, ok := app.(plugin.WindowController); ok {
		if err := plugin.NewWindowPlugin(plugin.WithWindowPluginController(ctrl)).RegisterOnRouter(router); err != nil {
			return err
		}
	}
	if err := notification.New().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := deep_link.New(
		deep_link.WithIdentifier(cfg.Identifier),
		deep_link.WithAppName(cfg.ProductName),
	).RegisterOnRouter(router); err != nil {
		return err
	}
	if err := menu.NewPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if b.updaterPlug != nil {
		if err := b.updaterPlug.RegisterOnRouter(router); err != nil {
			return err
		}
	}

	// 2. Register all 57 OpenPencil desktop shell commands (100% Pure Go, zero stubs)
	b.system.RegisterHandlers(router)
	b.grants.RegisterHandlers(router)
	b.launch.RegisterHandlers(router)
	b.fonts.RegisterHandlers(router)
	b.icons.RegisterHandlers(router)
	b.menu.RegisterHandlers(router)
	b.credentials.RegisterHandlers(router)
	b.network.RegisterHandlers(router)
	b.agents.RegisterHandlers(router)
	b.host.RegisterHandlers(router)
	b.updates.RegisterHandlers(router)

	return nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var cfg core.Config
	if err := json.Unmarshal(configBytes, &cfg); err != nil {
		logger.Error("parse gouri.conf.json failed", "err", err)
		os.Exit(1)
	}

	distFS, err := resolveDistFS()
	if err != nil {
		logger.Error("locate frontend dist failed", "err", err)
		os.Exit(1)
	}
	cfg.Assets = distFS

	appDataDir := resolveAppDataDir(cfg.Identifier)
	backend, err := NewAppBackend(cfg, appDataDir)
	if err != nil {
		logger.Error("init backend failed", "err", err)
		os.Exit(1)
	}

	router := ipc.NewRouter()
	var app *darwin.App

	opts := []darwin.Option{
		darwin.WithLogger(logger),
		darwin.WithInitScript(osInternalsInitScript()),
		darwin.WithInitScript(backend.capabilities.InitScript()),
		darwin.WithMenu(backend.menu.InitialMenu()),
		darwin.WithMenuHandler(func(id string) {
			if app != nil {
				_ = app.Emit("menu-event", id)
			}
		}),
		darwin.WithRouter(func(ctx context.Context, raw []byte) (string, error) {
			resp := router.HandleRaw(ctx, raw)
			return ipc.FormatResolveJS(resp)
		}),
		darwin.WithOnOpenURLs(func(urls []string) {
			backend.launch.HandleOpenURLs(urls)
		}),
		darwin.WithOnReopen(func(hasVisibleWindows bool) bool {
			if !hasVisibleWindows && app != nil {
				_ = app.ShowWindow("main")
				_ = app.FocusWindow("main")
			}
			return true
		}),
		darwin.WithOnExitRequested(func() bool {
			if app != nil && app.WindowExists("main") {
				_ = app.Emit("menu-event", "quit")
				return false
			}
			backend.host.StopAll(false)
			return true
		}),
	}
	opts = append(opts, darwin.SmokeTestOptionsFromEnv()...)

	// Optional E2E probe script injected when OPENPENCIL_GOURI_PROBE=1 for automated WKWebView verification.
	if probeScript := os.Getenv("OPENPENCIL_GOURI_PROBE_SCRIPT"); probeScript != "" {
		opts = append(opts, darwin.WithInitScript(probeScript))
	}

	app, err = darwin.NewApp(opts...)
	if err != nil {
		logger.Error("create darwin app failed", "err", err)
		os.Exit(1)
	}
	if err := app.Configure(cfg); err != nil {
		logger.Error("configure app failed", "err", err)
		os.Exit(1)
	}

	hostBridge := darwinAppHost{app: app}
	backend.menu.SetApplier(app)
	backend.launch.SetApp(hostBridge)
	backend.credentials.SetApp(app)
	backend.network.SetApp(hostBridge)
	backend.host.SetApp(hostBridge)

	if err := backend.RegisterAll(router, app, cfg); err != nil {
		logger.Error("register handlers failed", "err", err)
		os.Exit(1)
	}

	// Queue any startup file paths or deep links passed via argv.
	var startupFiles []string
	var startupURLs []string
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.HasPrefix(arg, "openpencil://") {
			startupURLs = append(startupURLs, arg)
		} else if isAssociatedDocPath(arg) {
			if abs, err := filepath.Abs(arg); err == nil {
				startupFiles = append(startupFiles, abs)
			}
		}
	}
	if len(startupFiles) > 0 {
		backend.launch.QueueOpenPaths(startupFiles)
	}
	if len(startupURLs) > 0 {
		backend.launch.HandleOpenURLs(startupURLs)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	backend.system.StartWatchers(bgCtx, hostBridge)
	backend.fonts.StartWatcher(bgCtx, app)

	if err := app.Run(); err != nil {
		logger.Error("app run exited with error", "err", err)
		os.Exit(1)
	}
	backend.host.StopAll(false)
}
