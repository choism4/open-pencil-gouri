# OpenPencil Desktop Shell Benchmark: Rust Tauri v2 vs. Pure Go Gouri (`v0.3.0` and `v0.13.0`)

Benchmarking the native desktop backend of [`open-pencil/open-pencil`](https://github.com/open-pencil/open-pencil) (MIT) on **Apple M4 Pro** — comparing upstream Rust Tauri v2 (`desktop/`) against the 100% Pure Go (`CGO_ENABLED=0`) Gouri backend (`gouri-backend/`) running the exact same upstream Vue + CanvasKit frontend with **0 lines changed in `src/`** and **57/57 macOS desktop commands** implemented.

The Rust column is carried over unchanged from the earlier unthrottled measurement and was not re-run for `v0.13.0`. The 20-worktree Rust figures are calculated from the measured single-worktree `target/` sizes (`20 × 4.42 GiB` debug; `20 × 6.72 GiB` debug + release).

## Hardware & Toolchain

| Parameter | Value |
|---|---|
| CPU | Apple M4 Pro (12 cores) |
| RAM | 24 GB |
| OS | macOS (arm64; `v0.13.0` measured on macOS `27.0.1`, build `26A434`) |
| Machine Load (`v0.13.0`, `2026-12-31`) | `5.75 / 8.60 / 7.74` before → `11.33 / 9.66 / 8.23` after (`uptime` 1m / 5m / 15m) |
| Rust Toolchain (prior run) | `rustc 1.98.1` (upstream `rust-toolchain.toml`), `CARGO_BUILD_JOBS=12`, `CARGO_INCREMENTAL=1`, `CARGO_BUILD_RUSTC_WRAPPER=""` |
| Go Toolchain | `go1.26.0 darwin/arm64`, `CGO_ENABLED=0` |
| Gouri Runtime | `v0.3.0` (prior baseline) and `v0.13.0` (`2026-12-31`, `Go stdlib + ebitengine/purego`, zero Cgo) |

## Results

| Metric | Rust Tauri v2 (`desktop/`, prior run) | Pure Go Gouri `v0.3.0` | Pure Go Gouri `v0.13.0` (`2026-12-31`) | `v0.13.0` vs. Rust |
|---|---:|---:|---:|---:|
| **20-Worktree Build Cache (Debug)** | 88.5 GiB (calculated: `20 × 4.42 GiB`) | 131.0 MiB (shared `GOCACHE`) | 307.2 MiB (shared `GOCACHE`) | **294.9× smaller** |
| **20-Worktree Build Cache (Debug + Release)** | 134.5 GiB (calculated: `20 × 6.72 GiB`) | 256.1 MiB (shared `GOCACHE`) | 609.4 MiB (shared `GOCACHE`) | **226.0× smaller** |
| **Clean Release Build** | 236.87 s (`3m 56.9s`) | 4.01 s (`-trimpath -ldflags="-s -w"`) | 9.67 s (median of 3) | **24.5× faster** |
| **Clean Debug Build** | 56.66 s | 4.20 s | 10.46 s (median of 3) | **5.4× faster** |
| **1-Line Incremental Rebuild** (median of 3) | 3.32 s (`3.32 / 3.32 / 6.51 s`) | 0.54 s (`0.54 / 0.53 / 0.56 s`) | 1.20 s (`1.27 / 1.20 / 1.20 s`) | **2.8× faster** |
| **Stripped Release Binary** | 12.65 MiB (`13,262,336 B`) | 8.11 MiB (`8,508,082 B`) | 18.06 MiB (`18,936,658 B`) | **1.43× larger** (`+5.41 MiB`) |
| **Frontend Changes in `src/`** | baseline | 0 lines changed (`git diff -- src/` empty) | 0 lines changed | — |
| **macOS Desktop Command Parity** | 57 / 57 | 57 / 57 (`0` stubs, `0` Cgo) | 57 / 57 (`0` stubs, `0` Cgo) | 100% |

### Where Gouri `v0.13.0` Is Larger or Slower

- **Stripped release binary vs. Rust:** `v0.13.0` is `18.06 MiB` (`18,936,658 B`), which is **1.43× larger** (`+5.41 MiB`, `+5,674,322 B`) than Rust's `12.65 MiB` (`13,262,336 B`). In `v0.3.0`, Gouri was smaller (`8.11 MiB`, `1.56× smaller`). This matches the Gouri `v0.6.0` window-runtime rewrite.
- **Stripped release binary vs. `v0.3.0`:** `2.23× larger` (`18.06 MiB` vs. `8.11 MiB`).
- **Build caches vs. `v0.3.0`:** `2.34× larger` for debug (`307.2 MiB` vs. `131.0 MiB`) and `2.38× larger` for debug + release (`609.4 MiB` vs. `256.1 MiB`).
- **Build times vs. `v0.3.0`:** slower in every timing (`2.49×` clean debug, `2.22×` incremental, `2.41×` clean release). Part of the timing increase reflects the larger codebase/dependency graph in `v0.13.0`, and part reflects higher background machine load during the `2026-12-31` run (`5.75 / 8.60 / 7.74` before → `11.33 / 9.66 / 8.23` after, vs. unthrottled in `v0.3.0`). Gouri remains faster than the prior Rust run in all three build-time metrics.

## Methodology

### Rust Tauri v2 (`desktop/`, prior run)
- Measured in `desktop/` with a fresh isolated `CARGO_TARGET_DIR`, pre-populated Cargo registry/dist, `CARGO_BUILD_RUSTC_WRAPPER=""`, `CARGO_BUILD_JOBS=12`, and `CARGO_INCREMENTAL=1` (no `sccache` or job throttling).
- **Clean Debug:** `cargo build` with empty `CARGO_TARGET_DIR` → `56,659 ms`, `target/` = `4,639,028 KiB` (`4.42 GiB`).
- **1-Line Incremental:** 1-line compiled change in `desktop/src/system/env.rs`, rebuilt 3 times with warm `target/` → `[3315, 3316, 6505] ms` (median `3,316 ms`).
- **Clean Release:** `cargo build --release` (upstream profile: `lto = true`, `codegen-units = 1`, `strip = true`) → `236,869 ms`, combined `target/` (debug + release) = `7,051,600 KiB` (`6.72 GiB`), stripped binary = `13,262,336` bytes.
- **20-Worktree Cache (calculated):** Cargo writes per-worktree `target/` directories by default (`20 × 4.42 GiB = 88.5 GiB` debug; `20 × 6.72 GiB = 134.5 GiB` debug + release).

### Pure Go Gouri `v0.3.0` (`gouri-backend/`, prior run)
- Measured in `gouri-backend/` with `CGO_ENABLED=0` and a fresh isolated `GOCACHE` per clean measurement.
- **Clean Debug:** `CGO_ENABLED=0 go build .` with empty `GOCACHE` → `4,203 ms`, `GOCACHE` = `134,152 KiB` (`131.0 MiB`).
- **1-Line Incremental:** 1-line compiled constant change in `gouri-backend/domain_system.go` (`memorySettleReads`), rebuilt 3 times with warm `GOCACHE` → `[542, 529, 562] ms` (median `542 ms`).
- **Clean Release:** `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" .` with empty `GOCACHE` → `4,010 ms`, stripped binary = `8,508,082` bytes (`8.11 MiB`).
- **20-Worktree Cache:** Go shares a single content-addressed `GOCACHE` across all worktrees on the machine (`131.0 MiB` debug; `256.1 MiB` debug + release).
- **Full `.app` Bundle (`gouri build`):** `1.10 s` (compiles stripped binary, bundles `dist/` + `AppIcon.icns`, writes `Info.plist`, ad-hoc signs `OpenPencil.app`).

### Pure Go Gouri `v0.13.0` (`gouri-backend/`, measured `2026-12-31`)
- Measured serially in `gouri-backend/` with `CGO_ENABLED=0`, pre-populated `GOMODCACHE`, and a fresh empty `GOCACHE` per clean run (no windows opened, nothing launched).
- Machine load (`uptime`): `5.75 / 8.60 / 7.74` before → `11.33 / 9.66 / 8.23` after.
- **Clean Debug (3 runs):** `CGO_ENABLED=0 go build .` with empty `GOCACHE` → `[10678.4, 9919.5, 10460.2] ms` (median `10,460.2 ms`), debug binary = `27,213,138` bytes (`25.95 MiB`), `GOCACHE` = `314,580 KiB` (`307.2 MiB`).
- **1-Line Incremental (3 runs):** 1-line compiled constant change in `gouri-backend/domain_system.go` (`memorySettleReads = 6` → `7` → `8` → `9`), rebuilt with warm debug `GOCACHE` → `[1274.2, 1203.4, 1200.8] ms` (median `1,203.4 ms`). Source file restored afterward.
- **Clean Release (3 runs):** `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" .` with empty `GOCACHE` → `[10794.3, 9672.6, 9439.5] ms` (median `9,672.6 ms`), stripped binary = `18,936,658` bytes (`18.06 MiB`).
- **Combined Debug + Release `GOCACHE`:** fresh `GOCACHE`, clean debug (`314,580 KiB` / `307.2 MiB`) followed by clean release → `623,996 KiB` (`609.4 MiB`).
- **20-Worktree Cache:** Go shares a single content-addressed `GOCACHE` across all worktrees (`307.2 MiB` debug; `609.4 MiB` debug + release).
- **Full `.app` Bundle:** not re-timed locally (no `dist/` built locally; assembled in `packaged-app.yml`).

## Live macOS `WKWebView` Verification (`v0.3.0` Baseline)

Packaged `OpenPencil.app` was launched live on macOS with `demo.fig` and probed inside `WKWebView`:

- Entry URL: `gouri://localhost/` (title: `OpenPencil`)
- CanvasKit rendering: **3 active canvases** (`1588×1524` 2× retina design canvases + `112×240` minimap), all 8 tour artboards rendered
- Runtime errors: **`uncaughtJsErrors: 0`**, **`consoleErrors: 0`**, **`brokenImages: 0`**, **`errorToasts: 0`**
- Native bridge probes: `font_files` returned **522** macOS system fonts, `webview_version` = `22625.1.29.11.28`, `system_accent_color` = `#007AFF`, `memory_pressure` = `normal`
- Backend unit tests: `CGO_ENABLED=0 go test -v ./...` — **11/11 suites PASS** (`0.046s`), `CGO_ENABLED=0 go vet ./...` clean
