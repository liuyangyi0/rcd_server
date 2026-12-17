# Repository Guidelines

## Project Structure & Module Organization

This repository contains two cooperating components:

- **Rust RCD serial gateway (root crate, Rust 2021)**: publishes serial acquisition data through OPC UA (and retains an optional disabled TCP module). The binary entry point is `src/main.rs` (with diagnostic binary `src/bin/serial_card_test.rs`); reusable modules are exposed from `src/lib.rs`. Core modules live under `src/`: `calc_engine/` handles expression parsing and evaluation, `serial/` handles port configuration and workers, `server/` contains OPC UA/TCP services, `model/` defines shared domain types, and `protocol.rs`, `config.rs`, `csv_parser.rs`, `runtime_cache.rs`, `broadcast.rs`, `logging.rs`, and `file_scanner.rs` support acquisition and runtime state. Runtime configs resolve via `RCD_CONFIG` or `<exe-dir>/config/config.toml` alongside `config/calc.toml` and `config/rcd*.csv` (the repo root also keeps a legacy/reference `calc.toml`). Integration tests are in `tests/`, with fixtures in `test_data/`. Tooling and packaging helpers live in `tools/`; `tools/nesting-check/` is a sibling Rust tool. Local Rust path dependencies are `serialport-rs/` and `vendor/async-opcua-server/` (patched via `[patch.crates-io]` for OPC UA StatusValue semantics).
- **Go OPC UA aggregation manager (`manager/`)**: standalone Go 1.26 module that aggregates multiple downstream gateways with per-session source selection, SQLite WAL persistence, REST/SSE APIs, and an embedded React/TypeScript/Vite Web UI under `manager/web/` (embedded via `go:embed` from `manager/web/dist/`). It uses a vendored Go OPC UA server fork in `manager/third_party/awcullen-opcua/` (configured via `replace` in `manager/go.mod`).

Treat `target/`, `musl_output/`, `tools/build/`, `tools/output/`, `manager/dist/`, and `manager/web/dist/` (except `embed-placeholder.txt`) as generated artifacts.

## Build, Test, and Development Commands

**Rust gateway (repo root):**
- `cargo build`: compile the main crate in debug mode.
- `cargo run`: run the gateway locally; ensure required runtime config files (`config/config.toml`, `config/calc.toml`, `config/rcd*.csv`) and PKI material are available first.
- `cargo test`: run unit tests in `src/` and integration tests in `tests/`.
- `cargo test calc_engine_comprehensive`: run the main calculation-engine integration suite.
- `cargo fmt`: format Rust code with rustfmt.
- `cargo clippy --all-targets --all-features`: run lint checks across library, binary, and tests.
- `.\build_musl.ps1`: build a static Linux musl release in Docker and copy it to `musl_output/rcd_server`.

**Go manager (`manager/` and `manager/third_party/awcullen-opcua/`):**
- `CGO_ENABLED=0 go test ./...`: run Go tests in `manager/` (and `CGO_ENABLED=0 go test ./ua ./server` in `manager/third_party/awcullen-opcua/`).
- `go vet -stdmethods=false ./...`: run Go static analysis across `manager/` and `manager/third_party/awcullen-opcua/`.
- `.\build.ps1`: from `manager/`, run Web tests/build, fork & manager Go tests, and build `manager/dist/RcdManager.exe`.

**Manager Web UI (`manager/web/`):**
- `npm ci`: install pinned frontend dependencies.
- `npm test -- --run`: run Vitest unit/component tests once.
- `npm run build`: run TypeScript check (`tsc -b`) and build embedded production assets into `manager/web/dist/`.

## Coding Style & Naming Conventions

Use standard Rust formatting with 4-space indentation via `cargo fmt`. Prefer `snake_case` for functions, modules, variables, and tests; use `PascalCase` for structs, enums, and traits. Keep module boundaries aligned with the current layout. Use `thiserror` or typed errors where possible, and keep logging through `log` macros (`info!`, `warn!`, `error!`).

## Testing Guidelines

Add focused unit tests beside the module under test using `#[test]` or `#[tokio::test]`. Put cross-module tests in `tests/`, and keep fixtures in `test_data/`. For calculation behavior, update `tests/calc_engine_comprehensive.rs` and compare against `tests/calc_expected_oracle.py` or CSV fixtures when relevant.

## Commit & Pull Request Guidelines

Recent history uses concise conventional-style subjects such as `fix: stabilize OPC startup data sync`, `feat: ...`, and `chore: ...`. Keep the first line imperative and scoped to the change. Pull requests should describe behavior changes, list validation commands run, link related issues, and call out config, PKI, serial-port, or protocol compatibility impacts.

## Security & Configuration Tips

Do not commit new private keys, certificates, device configs, or environment-specific serial settings unless explicitly intended. Review changes under `pki/`, `config/config.toml`, `config/calc.toml` (and legacy root `calc.toml`), manager PKI/database files, and runtime config files carefully because they can affect deployed gateway behavior. Keep secrets such as `RCD_MANAGER_OPC_PASSWORD` in environment variables rather than source or service command lines.
