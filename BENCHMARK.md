# OpenPencil Desktop Shell Benchmark: Rust Tauri v2 vs. Pure Go Gouri `v0.3.0`

Benchmarking the native desktop backend of [`open-pencil/open-pencil`](https://github.com/open-pencil/open-pencil) (MIT) on **unthrottled Apple M4 Pro** — comparing upstream Rust Tauri v2 (`desktop/`) against the 100% Pure Go (`CGO_ENABLED=0`) Gouri `v0.3.0` backend (`gouri-backend/`) running the exact same upstream Vue + CanvasKit frontend with **0 lines changed in `src/`** and **57/57 macOS desktop commands** implemented.

## Hardware & Toolchain

| Parameter | Value |
|---|---|
| CPU | Apple M4 Pro (12 cores, unthrottled) |
| RAM | 24 GB |
| OS | macOS (arm64) |
| Rust Toolchain | `rustc 1.98.1` (upstream `rust-toolchain.toml`), `CARGO_BUILD_JOBS=12`, `CARGO_INCREMENTAL=1`, `CARGO_BUILD_RUSTC_WRAPPER=""` |
| Go Toolchain | `go1.26.0 darwin/arm64`, `CGO_ENABLED=0` |
| Gouri Runtime | `v0.3.0` (`Go stdlib + ebitengine/purego` runtime core, zero Cgo) |

## Results

| Metric | Rust Tauri v2 (`desktop/`) | Pure Go Gouri `v0.3.0` (`gouri-backend/`) | Speedup / Reduction |
|---|---:|---:|---:|
| **20-Worktree Build Cache (Debug)** | **88.5 GiB** (`20 × 4.42 GiB`) | **131.0 MiB** (shared `GOCACHE`) | **692× smaller** |
| **20-Worktree Build Cache (Debug + Release)** | **134.5 GiB** (`20 × 6.72 GiB`) | **256.1 MiB** (shared `GOCACHE`) | **538× smaller** |
| **Clean Release Build** | **236.87 s** (`3m 56.9s`) | **4.01 s** (`-trimpath -ldflags="-s -w"`) | **59.1× faster** |
| **Clean Debug Build** | **56.66 s** | **4.20 s** | **13.5× faster** |
| **1-Line Incremental Rebuild** (median of 3) | **3.32 s** (`3.32 / 3.32 / 6.51 s`) | **0.54 s** (`0.54 / 0.53 / 0.56 s`) | **6.1× faster** |
| **Stripped Release Binary** | 12.65 MiB (`13,262,336 B`) | 8.11 MiB (`8,508,082 B`) | **1.56× smaller** |
| **Frontend Changes in `src/`** | baseline | **0 lines changed** (`git diff -- src/` empty) | — |
| **macOS Desktop Command Parity** | 57 / 57 | **57 / 57** (`0` stubs, `0` Cgo) | 100% |

## Methodology

### Rust Tauri v2 (`desktop/`)
- Measured in `desktop/` with a fresh isolated `CARGO_TARGET_DIR`, pre-populated Cargo registry/dist, `CARGO_BUILD_RUSTC_WRAPPER=""`, `CARGO_BUILD_JOBS=12`, and `CARGO_INCREMENTAL=1` (no `sccache` or job throttling).
- **Clean Debug:** `cargo build` with empty `CARGO_TARGET_DIR` → `56,659 ms`, `target/` = `4,639,028 KiB` (`4.42 GiB`).
- **1-Line Incremental:** 1-line compiled change in `desktop/src/system/env.rs`, rebuilt 3 times with warm `target/` → `[3315, 3316, 6505] ms` (median `3,316 ms`).
- **Clean Release:** `cargo build --release` (upstream profile: `lto = true`, `codegen-units = 1`, `strip = true`) → `236,869 ms`, combined `target/` (debug + release) = `7,051,600 KiB` (`6.72 GiB`), stripped binary = `13,262,336` bytes.
- **20-Worktree Cache:** Cargo writes per-worktree `target/` directories by default (`20 × 4.42 GiB = 88.5 GiB` debug; `20 × 6.72 GiB = 134.5 GiB` debug + release).

### Pure Go Gouri `v0.3.0` (`gouri-backend/`)
- Measured in `gouri-backend/` with `CGO_ENABLED=0` and a fresh isolated `GOCACHE` per clean measurement.
- **Clean Debug:** `CGO_ENABLED=0 go build .` with empty `GOCACHE` → `4,203 ms`, `GOCACHE` = `134,152 KiB` (`131.0 MiB`).
- **1-Line Incremental:** 1-line compiled constant change in `gouri-backend/domain_system.go` (`memorySettleReads`), rebuilt 3 times with warm `GOCACHE` → `[542, 529, 562] ms` (median `542 ms`).
- **Clean Release:** `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" .` with empty `GOCACHE` → `4,010 ms`, stripped binary = `8,508,082` bytes (`8.11 MiB`).
- **20-Worktree Cache:** Go shares a single content-addressed `GOCACHE` across all worktrees on the machine (`131.0 MiB` debug; `256.1 MiB` debug + release).
- **Full `.app` Bundle (`gouri build`):** `1.10 s` (compiles stripped binary, bundles `dist/` + `AppIcon.icns`, writes `Info.plist`, ad-hoc signs `OpenPencil.app`).

## Live macOS `WKWebView` Verification

Packaged `OpenPencil.app` was launched live on macOS with `demo.fig` and probed inside `WKWebView`:

- Entry URL: `gouri://localhost/` (title: `OpenPencil`)
- CanvasKit rendering: **3 active canvases** (`1588×1524` 2× retina design canvases + `112×240` minimap), all 8 tour artboards rendered
- Runtime errors: **`uncaughtJsErrors: 0`**, **`consoleErrors: 0`**, **`brokenImages: 0`**, **`errorToasts: 0`**
- Native bridge probes: `font_files` returned **522** macOS system fonts, `webview_version` = `22625.1.29.11.28`, `system_accent_color` = `#007AFF`, `memory_pressure` = `normal`
- Backend unit tests: `CGO_ENABLED=0 go test -v ./...` — **11/11 suites PASS** (`0.046s`), `CGO_ENABLED=0 go vet ./...` clean
