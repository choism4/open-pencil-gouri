# OpenPencil on Pure Go Gouri `v0.3.0` (`CGO_ENABLED=0`)

A 100% Pure Go (`CGO_ENABLED=0`) desktop shell migration of [`open-pencil/open-pencil`](https://github.com/open-pencil/open-pencil) (MIT) powered by [Gouri `v0.3.0`](https://github.com/choism4/gouri) (`Go stdlib + ebitengine/purego` runtime core).

- **0 lines changed in `src/`** (`git diff --name-only -- src/` is empty)
- **57/57 macOS desktop commands** implemented in Pure Go (`0` stubs, `0` Cgo)
- **Live macOS `WKWebView` verified** — CanvasKit WebGL/WASM canvas, layers, rulers, minimap, inspector, system fonts, native menus, and Minisign updater running with **0 uncaught JS errors** and **0 console errors**

![OpenPencil running live in macOS WKWebView on Pure Go Gouri](./open-pencil-gouri-live.png)

## Benchmark Summary (Apple M4 Pro, 12-Core Unthrottled)

Full methodology and raw trials in [BENCHMARK.md](./BENCHMARK.md).

| Metric | Rust Tauri v2 (`desktop/`) | Pure Go Gouri `v0.3.0` (`gouri-backend/`) | Improvement |
|---|---:|---:|---:|
| **20-Worktree Build Cache** (Debug + Release) | 134.5 GiB (`20 × 6.72 GiB`) | **256.1 MiB** (shared `GOCACHE`) | **538× smaller** |
| **Clean Release Build** | 236.87 s (`3m 56.9s`) | **4.01 s** | **59.1× faster** |
| **Clean Debug Build** | 56.66 s | **4.20 s** | **13.5× faster** |
| **1-Line Incremental Rebuild** (median of 3) | 3.32 s | **0.54 s** | **6.1× faster** |

## What Was Migrated

Only `vite.config.ts` adds an opt-in `GOURI=1` alias block mapping `@tauri-apps/*` imports to `@gouri-apps/tauri-compat` outside `src/`. The entire Vue + CanvasKit frontend runs unmodified.

All 57 macOS production `#[tauri::command]` handlers from `desktop/src/lib.rs` are implemented in `gouri-backend/` with zero Cgo and zero stubs:

- **Files, Grants & `.fig` Compression (`domain_files.go`):** scoped document asset reads with traversal guards, atomic `.saving` partial paths, Pure Go zstd `.fig`/`.jam`/`.deck` binary canvas compression (`compress_fig_canvas`), native macOS pasteboard image & Sketch clipboard extraction.
- **System Fonts (`domain_fonts.go`):** macOS system & user font scanning (`font_files`, `family_font_files`), range-sliced binary reads (`read_font_file`), and directory watcher.
- **Native Menus & Recent Files (`domain_menu.go`):** schema-driven macOS menu bar built from `assets/menu.json` and `assets/app-menu.json` via Gouri `pkg/plugin/menu`, feature gates, disabled/checked state sync, and recent files submenu.
- **Self-Updater (`domain_updates.go`):** Minisign signature verification (`assets/updater.key.pub`) and stable/nightly feed selection via Gouri `pkg/plugin/updater`.
- **Keychain Credentials (`domain_credentials.go`):** macOS Keychain storage with strict reference validation and user-cancel circuit breaker (`credential_access_paused` / `credential_retry_access`).
- **Network, OAuth & Web Capture (`domain_network.go`):** streaming binary HTTP proxy over Gouri IPC channels (`proxy_http_request` / `cancel_http_request`), local ChatGPT OAuth callback listener, and offscreen web page renderer.
- **AI Agents, Skills & MCP Host (`domain_agents.go`, `domain_host.go`):** agent CLI discovery, `.agents/skills` & `.claude/skills` folder reader, MCP HMAC-SHA256 client token derivation, child process host streaming, and permission window queue.
- **System, Launch & SF Symbols (`domain_system.go`, `domain_launch.go`, `domain_icons.go`, `domain_capabilities.go`):** WebKit version, macOS accent color & memory pressure watchers, panic log handoff, compact window frame preference, deep links (`open-pencil://`), and SF Symbols catalogue/rendering.

## Build & Run

```bash
# 1. Build frontend with opt-in Gouri compat aliases (src/ untouched)
GOURI=1 bun x vite build

# 2. Run Pure Go backend unit tests (11/11 suites, CGO_ENABLED=0)
cd gouri-backend
CGO_ENABLED=0 go test -v ./...

# 3. Package OpenPencil.app with Gouri CLI
gouri build --out /tmp/open-pencil-bundle
open /tmp/open-pencil-bundle/OpenPencil.app
```

## License & Attribution

OpenPencil is created by the [`open-pencil/open-pencil`](https://github.com/open-pencil/open-pencil) authors and licensed under the MIT License (see [LICENSE](./LICENSE)).
Gouri is licensed under the MIT License ([`choism4/gouri`](https://github.com/choism4/gouri)).
