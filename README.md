# OpenPencil on Pure Go Gouri `v0.13.0` (`CGO_ENABLED=0`)

A 100% Pure Go (`CGO_ENABLED=0`) desktop shell migration of [`open-pencil/open-pencil`](https://github.com/open-pencil/open-pencil) (`v0.18.0`, forked prior to upstream `e826319`, MIT) powered by [Gouri `v0.13.0`](https://github.com/choism4/gouri) (`Go stdlib + ebitengine/purego`).

- **0 lines changed in `src/`** relative to the fork base prior to `e826319` (`git diff HEAD --name-only -- src/` is empty; desktop integration uses an opt-in `GOURI=1` `@tauri-apps/*` -> `.gouri/tauri-compat/*` alias block in `vite.config.ts`)
- **Build tool differs from upstream:** Vite is bumped from `8.1.4` to `8.1.7` (and `vitepress`'s Vite from `8.2.1` to `8.2.6` via override) to fix GHSA-p4f5-76q4-ffq7; `src/` remains unchanged.
- **All 57 macOS desktop commands implemented in Pure Go (`CGO_ENABLED=0`)** across `gouri-backend/`, plus a macOS SwiftUI/CoreGraphics helper for SF Symbols vector outline extraction (`sf_symbols_render`)
- **Per-window IPC isolation, scoped filesystem grants, CSP headers & SSRF protection** — enforced through `gouri/pkg/ipc.IPCPolicy` (`main`, `permission`, `updater`), scoped FS allow/deny lists, symlink-safe grant checks on `allow_save_partial`, and `DialContext` + `CheckRedirect` IP validation
- **Live macOS `WKWebView` & cross-OS build verified** — `OpenPencil.app` booted on macOS with CanvasKit WebGL/WASM canvas, layers, rulers, inspector, `522` system font files, `8,526` SF Symbols, **0 JS errors**, **0 console errors**, and **0 broken images**; `CGO_ENABLED=0` backend also builds cleanly for `GOOS=linux` and `GOOS=windows`

![OpenPencil running live in macOS WKWebView on Pure Go Gouri](./open-pencil-gouri-live.png)

## Benchmark Summary (Apple M4 Pro)

Full methodology, raw trials, and machine load notes in [BENCHMARK.md](./BENCHMARK.md). The Rust column is carried over unchanged from the earlier measurement (not re-run). The 20-worktree Rust figure is calculated from the single-worktree `target/` directory (`20 × 6.72 GiB`).

| Metric | Rust Tauri v2 (`desktop/`, prior run) | Pure Go Gouri `v0.3.0` | Pure Go Gouri `v0.13.0` (`2026-12-31`) | `v0.13.0` vs. Rust |
|---|---:|---:|---:|---:|
| **20-Worktree Build Cache** (Debug + Release) | 134.5 GiB (calculated: `20 × 6.72 GiB`) | 256.1 MiB (shared `GOCACHE`) | 609.4 MiB (shared `GOCACHE`) | **226.0× smaller** |
| **Clean Release Build** | 236.87 s (`3m 56.9s`) | 4.01 s | 9.67 s (median of 3) | **24.5× faster** |
| **Clean Debug Build** | 56.66 s | 4.20 s | 10.46 s (median of 3) | **5.4× faster** |
| **1-Line Incremental Rebuild** (median of 3) | 3.32 s | 0.54 s | 1.20 s | **2.8× faster** |
| **Stripped Release Binary** | 12.65 MiB (`13,262,336 B`) | 8.11 MiB (`8,508,082 B`) | 18.06 MiB (`18,936,658 B`) | **1.43× larger** (`+5.41 MiB`) |

Compared with `v0.3.0`, Gouri `v0.13.0` produces a larger stripped release binary (now larger than Rust's `12.65 MiB` binary, matching the `v0.6.0` window-runtime rewrite), uses more `GOCACHE` space (`2.38×` for debug + release), and built slower in this run (`2.2×–2.5×`, measured under background load `5.75 / 8.60 / 7.74` → `11.33 / 9.66 / 8.23` vs. the unthrottled `v0.3.0` run).

## What Was Migrated

Outside `src/`, `vite.config.ts` adds an opt-in `GOURI=1` alias block mapping `@tauri-apps/api/*`, `@tauri-apps/plugin-fs`, `@tauri-apps/plugin-dialog`, `@tauri-apps/plugin-opener`, and `@tauri-apps/plugin-updater` to `.gouri/tauri-compat/*`.

- **Security, Capabilities & Scoped FS (`domain_security.go`, `domain_files.go`, `gouri.conf.json`):** per-window `DefaultDeny` `IPCPolicy` isolating `permission` and `updater` windows from editor commands; scoped `plugin/fs` allow/deny directories (`~/.ssh`, `~/Library/LaunchAgents`, Homebrew prefixes, and MCP configs blocked); `allow_save_partial` grant verification; automatic CSP header injection from `gouri.conf.json`; atomic `.saving` writes, Pure Go zstd `.fig`/`.jam`/`.deck` compression, and AppKit pasteboard integration.
- **System Fonts (`domain_fonts.go`, `domain_fonts_darwin.go`):** macOS `CTFontDescriptor` CoreText resolution (`purego`) with OpenType `'name'` table fallback, range-sliced `read_font_file`, cross-OS directory discovery, and watcher events.
- **Native Menus, Close Guard & Crash Recovery (`domain_menu.go`, `main.go`):** `MenuItem.Checked` native checkmarks synced via `ToggleIfCheckbox`, recent files submenu, `onCloseRequested` close guard, `OnWebContentProcessTerminate` auto-reload recovery, and `OnNavigation` external link forwarding via `plugin:opener`.
- **Updates (`domain_updates.go`, `domain_capabilities.go`):** This port does not update itself; new versions are on its release page. The updater code (`updater.WithInstaller`, `AddPending`, `plugin-updater.js`) stays in the source and is switched off.
- **Keychain Credentials (`domain_credentials_darwin.go`, `domain_credentials_other.go`):** macOS Keychain storage with strict reference validation and user-cancel circuit breaker.
- **Network, OAuth & Headless `WKWebView` (`domain_network.go`, `domain_network_darwin.go`):** binary channel streaming (`onBody`) over `proxy_http_request` with `DialContext` + `CheckRedirect` SSRF blocking, local ChatGPT OAuth listener, and ephemeral non-persistent offscreen `WKWebView` page capture for `render_web_page`.
- **AI Agents, Skills & ACP/MCP Permission Queue (`domain_agents.go`, `domain_host.go`):** agent CLI discovery, `.agents/skills` & `.claude/skills` reader, MCP HMAC-SHA256 client tokens, ACP `session/request_permission` & MCP consent prompt queuing, and `OnPageLoad` child-process cleanup.
- **System, Launch, Single Instance & SF Symbols (`domain_system*.go`, `domain_launch.go`, `domain_icons*.go`, `main.go`):** `openpencil://` deep-link scheme (`deep_link.WithSchemes("openpencil")`), `single_instance` second-launch forwarding, `CFBundleURLTypes` / `CFBundleDocumentTypes` / `NSMicrophoneUsageDescription` / `Entitlements.plist`, and native SwiftUI/CoreGraphics vector outline extraction (`sf_symbols_render`).

## Build & Run

```bash
# 1. Build the workspace packages & frontend with opt-in Gouri compat aliases (src/ untouched)
bun run build:packages
GOURI=1 bun x vite build

# 2. Run Pure Go backend tests & cross-OS build checks (CGO_ENABLED=0)
cd gouri-backend
CGO_ENABLED=0 go test -count=1 ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./...

# 3. Package & run OpenPencil.app with Gouri v0.13.0 CLI
cd ..
gouri build --dir gouri-backend --out /tmp/open-pencil-bundle
open /tmp/open-pencil-bundle/OpenPencil.app
```

## License & Attribution

OpenPencil is created by the [`open-pencil/open-pencil`](https://github.com/open-pencil/open-pencil) authors and licensed under the MIT License (see [LICENSE](./LICENSE)).
Gouri is licensed under the MIT License ([`choism4/gouri`](https://github.com/choism4/gouri)).
