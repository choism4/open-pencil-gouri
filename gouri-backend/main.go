package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/choism4/gouri/pkg/core"
	"github.com/choism4/gouri/pkg/ipc"
	"github.com/choism4/gouri/pkg/plugin"
	"github.com/choism4/gouri/pkg/plugin/deep_link"
	"github.com/choism4/gouri/pkg/plugin/menu"
	"github.com/choism4/gouri/pkg/plugin/notification"
	"github.com/choism4/gouri/pkg/plugin/single_instance"
	"github.com/choism4/gouri/pkg/plugin/updater"
	"github.com/choism4/gouri/pkg/protocol"
	"github.com/choism4/gouri/pkg/runtime"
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
	host := NewHostState(caps, agents, grants)
	system := NewSystemState(appDataDir, cfg.Version)
	fonts := NewFontsState()
	icons := NewSFSymbolsState()
	creds := NewCredentialsState(nil)
	netState := NewNetworkState()

	var upPlug *updater.Plugin
	if caps.SelfUpdate {
		upCfg := updater.Config{
			Endpoints:      []string{stableFeedURL},
			PublicKey:      strings.TrimSpace(updaterPubKey),
			CurrentVersion: cfg.Version,
		}
		if cfg.Plugins != nil && cfg.Plugins.Updater != nil {
			if len(cfg.Plugins.Updater.Endpoints) > 0 {
				upCfg.Endpoints = cfg.Plugins.Updater.Endpoints
			}
			if strings.TrimSpace(cfg.Plugins.Updater.PubKey) != "" {
				upCfg.PublicKey = strings.TrimSpace(cfg.Plugins.Updater.PubKey)
			}
		}
		upOpts := []updater.Option{
			updater.WithConfig(upCfg),
			updater.WithCurrentVersion(cfg.Version),
			updater.WithChannelSenderResolver(func(ctx context.Context) ipc.ChannelSender {
				windowLabel := ipc.WindowLabelFromContext(ctx)
				return ipc.ChannelSenderFunc(func(js string) error {
					host.mu.Lock()
					app := host.app
					host.mu.Unlock()
					if app == nil {
						return nil
					}
					return app.EvalWindow(windowLabel, js)
				})
			}),
		}
		if bundlePath := updater.CurrentAppBundlePath(); bundlePath != "" {
			upOpts = append(upOpts, updater.WithInstaller(updater.NewBundleInstaller(bundlePath, false)))
		}
		upPlug = updater.New(upOpts...)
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
	// 1. Register scoped built-in Gouri v0.4.0 plugins (Zero-Cgo)
	if err := RegisterScopedFSAndDialog(router, app, b.appDataDir, b.grants, b.capabilities); err != nil {
		return err
	}
	if err := plugin.NewClipboardPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewShellPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := plugin.NewOpenerPlugin().RegisterOnRouter(router); err != nil {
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
	if err := plugin.NewEventPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := notification.New().RegisterOnRouter(router); err != nil {
		return err
	}
	if err := deep_link.New(
		deep_link.WithIdentifier(cfg.Identifier),
		deep_link.WithAppName(cfg.ProductName),
		deep_link.WithSchemes("openpencil"),
	).RegisterOnRouter(router); err != nil {
		return err
	}
	if err := menu.NewPlugin().RegisterOnRouter(router); err != nil {
		return err
	}
	if b.updaterPlug != nil {
		if app != nil {
			if err := b.updaterPlug.Register(app); err != nil {
				return err
			}
		}
		if err := b.updaterPlug.RegisterOnRouter(router); err != nil {
			return err
		}
	}

	// 2. Register all 57 OpenPencil desktop shell commands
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

func isSmokeTestEnabled() (bool, time.Duration) {
	enabled := false
	for _, arg := range os.Args[1:] {
		if arg == "--smoke-test" || arg == "--smoke-test=1" || arg == "--smoke-test=true" {
			enabled = true
			break
		}
	}
	if !enabled {
		v := strings.ToLower(strings.TrimSpace(os.Getenv("GOURI_SMOKE_TEST")))
		enabled = v == "1" || v == "true" || v == "yes"
	}
	timeout := 10 * time.Second
	if raw := strings.TrimSpace(os.Getenv("GOURI_SMOKE_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		}
	}
	return enabled, timeout
}

func isDevModeEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("GOURI_DEV")))
	return v == "1" || v == "true" || os.Getenv("GOURI_DEV_URL") != ""
}

func isAppInternalURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "gouri" || scheme == "about" || scheme == "blob" || scheme == "data" {
		return true
	}
	if scheme == "http" || scheme == "https" {
		host := strings.ToLower(u.Hostname())
		return host == "localhost" || host == "127.0.0.1"
	}
	return false
}

func classifyLaunchArgs(args []string, cwd string) (files []string, urls []string) {
	for _, arg := range args {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.HasPrefix(arg, "openpencil://") {
			urls = append(urls, arg)
			continue
		}
		if isAssociatedDocPath(arg) {
			p := arg
			if !filepath.IsAbs(p) && cwd != "" {
				p = filepath.Join(cwd, p)
			}
			if abs, err := filepath.Abs(p); err == nil {
				files = append(files, abs)
			}
		}
	}
	return files, urls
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

	smokeEnabled, smokeTimeout := isSmokeTestEnabled()
	devMode := !smokeEnabled && isDevModeEnabled()
	if devURL := strings.TrimSpace(os.Getenv("GOURI_DEV_URL")); devURL != "" {
		cfg.Build.DevURL = devURL
	}

	var protoOpts []protocol.RouterOption
	if !devMode && cfg.Assets != nil {
		fsOpts := []protocol.FSOption{protocol.WithSPAFallback(true)}
		if csp := strings.TrimSpace(cfg.App.Security.CSP); csp != "" {
			fsOpts = append(fsOpts, protocol.WithHeaders(map[string]string{
				"Content-Security-Policy": csp,
			}))
		}
		protoOpts = append(protoOpts, protocol.WithAssetProvider(protocol.NewFSAssetProvider(cfg.Assets, fsOpts...)))
	}
	protoRouter, err := protocol.NewFromConfig(cfg, devMode, nil, protoOpts...)
	if err != nil {
		logger.Error("create protocol router failed", "err", err)
		os.Exit(1)
	}

	appDataDir := resolveAppDataDir(cfg.Identifier)
	backend, err := NewAppBackend(cfg, appDataDir)
	if err != nil {
		logger.Error("init backend failed", "err", err)
		os.Exit(1)
	}

	policy := BuildOpenPencilIPCPolicy(DefaultAllowedOrigins)
	router := ipc.NewRouter()
	router.SetPolicy(policy)

	var hostBridge AppHost
	entryURL := "gouri://localhost/"
	if devMode && cfg.Build.DevURL != "" {
		entryURL = cfg.Build.DevURL
	}

	opts := []runtime.AppOption{
		runtime.WithLogger(logger),
		runtime.WithAssetProvider("gouri", protoRouter),
		runtime.WithIPCPolicy(policy),
		runtime.WithInitScript(osInternalsInitScript()),
		runtime.WithInitScript(backend.capabilities.InitScript()),
		runtime.WithMenu(backend.menu.InitialMenu()),
		runtime.WithMenuHandler(func(id string) {
			backend.menu.ToggleIfCheckbox(id)
			if hostBridge != nil {
				_ = hostBridge.Emit("menu-event", id)
			}
		}),
		runtime.WithRouter(func(ctx context.Context, raw []byte) (string, error) {
			resp := router.HandleRaw(ctx, raw)
			return ipc.FormatResolveJS(resp)
		}),
		runtime.WithOnOpenURLs(func(urls []string) {
			backend.launch.HandleOpenURLs(urls)
		}),
		runtime.WithOnReopen(func(hasVisibleWindows bool) bool {
			if !hasVisibleWindows && hostBridge != nil {
				_ = hostBridge.ShowWindow("main")
				_ = hostBridge.FocusWindow("main")
			}
			return true
		}),
		runtime.WithOnWindowCloseRequested(func(label string) bool {
			if label == permissionWindowLabel {
				backend.host.RefuseAllPermissions()
			}
			return true
		}),
		runtime.WithOnExitRequested(func() bool {
			if hostBridge != nil && hostBridge.WindowExists("main") {
				_ = hostBridge.Emit("menu-event", "quit")
				return false
			}
			backend.host.StopAll(false)
			return true
		}),
		runtime.WithOnPageLoad(func(ev core.PageLoadEvent) {
			if ev.WindowLabel == core.DefaultWindowLabel && ev.Event == core.PageLoadStarted {
				backend.host.StopAll(true)
			}
		}),
		runtime.WithOnWebContentProcessTerminate(func(label string) {
			if hostBridge != nil {
				_ = hostBridge.ReloadWindow(label)
			}
		}),
		runtime.WithOnNavigation(func(req core.NavigationRequest) bool {
			if req.IsNewWindow {
				if req.WindowLabel == core.DefaultWindowLabel {
					if parsed, err := validateExternalURL(req.URL); err == nil {
						_ = openURLInSystemBrowser(parsed.String())
					}
				}
				return false
			}
			if !req.IsMainFrame || isAppInternalURL(req.URL) {
				return true
			}
			if req.NavigationType == core.NavigationLinkClicked {
				if parsed, err := validateExternalURL(req.URL); err == nil {
					_ = openURLInSystemBrowser(parsed.String())
				}
			}
			return false
		}),
	}
	if smokeEnabled {
		opts = append(opts, runtime.WithSmokeTest(smokeTimeout))
	} else if devMode {
		opts = append(opts, runtime.WithDevMode(true))
	}

	// Optional E2E probe script injected when OPENPENCIL_GOURI_PROBE_SCRIPT is set for automated verification.
	if probeScript := os.Getenv("OPENPENCIL_GOURI_PROBE_SCRIPT"); probeScript != "" {
		opts = append(opts, runtime.WithInitScript(probeScript))
	}

	app, err := runtime.NewApp(opts...)
	if err != nil {
		logger.Error("create gouri runtime app failed", "err", err)
		os.Exit(1)
	}
	if err := app.Configure(cfg); err != nil {
		logger.Error("configure app failed", "err", err)
		os.Exit(1)
	}

	hostBridge = newPlatformHost(app, entryURL)
	backend.menu.SetApplier(hostBridge)
	backend.launch.SetApp(hostBridge)
	backend.credentials.SetApp(app)
	backend.network.SetApp(hostBridge)
	backend.host.SetApp(hostBridge)

	if err := backend.RegisterAll(router, app, cfg); err != nil {
		logger.Error("register handlers failed", "err", err)
		os.Exit(1)
	}

	siPlug := single_instance.NewPlugin(cfg.Identifier, single_instance.WithOnSecondInstance(func(args []string, cwd string) {
		files, urls := classifyLaunchArgs(args, cwd)
		if len(files) > 0 {
			backend.launch.QueueOpenPaths(files)
		}
		if len(urls) > 0 {
			backend.launch.HandleOpenURLs(urls)
		}
		if hostBridge != nil {
			_ = hostBridge.ShowWindow("main")
			_ = hostBridge.FocusWindow("main")
		}
	}))
	primary, siErr := siPlug.RegisterAndAcquire(app)
	if siErr != nil {
		logger.Warn("single-instance lock failed; continuing", "err", siErr)
	} else if !primary {
		os.Exit(0)
	} else {
		defer func() { _ = siPlug.Close() }()
	}

	cwd, _ := os.Getwd()
	startupFiles, startupURLs := classifyLaunchArgs(os.Args[1:], cwd)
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
		CloseHeadlessRenderWebView()
		backend.host.StopAll(false)
		os.Exit(1)
	}
	CloseHeadlessRenderWebView()
	backend.host.StopAll(false)
}
