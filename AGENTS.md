# AGENTS.md

Guidance for coding agents and contributors working in `ftpfast`.

## Project Overview

`ftpfast` is a super ftp implementation that implements multipart delivery for faster transfers of large files. It is **100% pure Go** (`CGO_ENABLED=0`, Go 1.21, **zero external dependencies**). 

Before designing, planning, or adding new features, consult [docs/SPEC.md](docs/SPEC.md) for the complete specification. 

## Adding Functionality (Superpowers Workflow)

When adding new features use the **superpowers** skills/workflow:
- **Design first (`brainstorming`)**: Explore requirements, consult [docs/SPEC.md](docs/SPEC.md) and existing conventions, and agree on the design before writing implementation code.
- **Plan (`writing-plans`)**: Consult [docs/SPEC.md](docs/SPEC.md) (including its Feature Extension Checklists, keybinding/theme rules, and dialog specs) when planning new features, and break multi-step changes into concrete tasks referencing exact files, symbols, and tests.
- **Implement with TDD (`test-driven-development`, `executing-plans` / `subagent-driven-development`)**
- **Verify (`verification-before-completion`)**: Always run Go linting (`gofmt -l src/`, `make vet`, `go fix -diff ./src` if supported, and any available linters such as `golangci-lint`, `staticcheck`, or IDE inspections via `jetbrains_air_ide` `get_file_problems --errorsOnly false`), fix all lint and build warnings, and run `make test && make build` to confirm all checks pass before reporting work complete.

## GitHub Branches, Pull Requests, and Build Number

- Manage features and other changes on separate GitFlow-style branches named `<type>/<YYYY-MM-DD>/<branch-description>`, using the current local date without a time and a short, hyphenated description (for example, `feature/2026-12-12/add-search`). Use an appropriate type such as `feature`, `release`, or `hotfix`.
- Before starting a new feature, ask the user about creating a separate branch and obtain approval before creating or switching branches. Do not commit directly to a shared branch unless explicitly instructed.
- When preparing a GitHub change without a supplied commit description, use `<brief summary of changes>` as the default commit subject.
- When asked to push changes, prepare a default pull request title of `feat: <brief summary of changes>` and a description with `Summary` and `Verification` sections describing the actual changes and checks performed, unless the user supplies them. Do not create a pull request unless explicitly requested.
- Do not commit or push unless explicitly requested.

## Repository Layout

- `go.mod` — Go 1.21 module, zero third-party packages.
- `Makefile` — Build, `go vet`, `go test`, install, and 6-target release cross-compilation.
- `README.md` — End-user documentation, install steps (Linux & OS X/macOS), shortcuts 
- `install.sh` — Installer script for Linux and macOS.
- `docs/SPEC.md` — Authoritative technical and UI specification derived from the codebase.
- `docs/CLIENT_API_SPEC.md` — Language independent API specification that every client SDK must follow.
- `src/` —  source code location 
- `clients/` — Client SDKs (`golang/`, `nodejs/` TypeScript, `.net/` C#). Each is a separate module/project outside the root Go module, so the root zero-dependency and Go 1.21 rules apply to the Go SDK (`go 1.21`, standard library only) but `make vet`/`make test` do not cover them; use `make clients-test`. Keep the three SDKs and `docs/CLIENT_API_SPEC.md` in sync.
- `examples/` — One upload-comparison example per SDK (500 MB, multipart vs. single stream).

## Commands

Run from `/Users/dave/git/ftpfast`:

```sh
make vet     # go vet ./src
make test    # go vet ./src && go test -v ./src
make build   # CGO_ENABLED=0 static binary 
make cross   # cross-compile linux/{amd64,arm64,armv7,armv6} & darwin/{amd64,arm64} -> dist/
```

Always run Go linting (`gofmt -l src/`, `make vet`, `go fix -diff ./src` if supported, and any available Go linters such as `golangci-lint`, `staticcheck`, or IDE inspections via `jetbrains_air_ide` `get_file_problems --errorsOnly false`), fix all lint and build warnings, and run `make test && make build` before reporting work complete.

## Non-Negotiable Technical Guidelines

1. **Zero external dependencies & `CGO_ENABLED=0`**:
   - Never add third-party modules to `go.mod`. Everything must use the Go standard library only.
   - Maintain **Go 1.21** compatibility (`go.mod` specifies `go 1.21`). For example, do **not** use `t.Chdir` (Go 1.24+); use `os.Getwd()` / `os.Chdir` with `defer` in tests.
   - Keep `CGO_ENABLED=0` clean (no cgo imports).

2. **Rune-safe indexing everywhere in text/UI logic**:
   - Buffer columns (`v.col`, `v.lft`), input cursors (`p`, `vo`), menu widths, and truncation MUST use `runeLen`, `runeAt`, `runeSlice`, `runePad`, and `runeIdx` from `src/util.go`—never byte lengths/slices on user text.
   - `putText` replaces control runes (`< 32`) with spaces and clips to `[0, cols)` / `[0, rows)`.

3. **Terminal & Exit Safety**:
   - Never call `os.Exit` inside `ui.go` / `editor.go` / `term.go`; exit the editor loop via `panic(exitErr(code))` so `runCLI`'s `defer tty(false)` restores terminal state and mouse tracking cleanly.
   - Only `SIGWINCH`, `SIGTERM`, and `SIGHUP` are trapped in `tty(true)` (only when `in == os.Stdin`). Tests replace `in` and `out`, so keep TTY/ioctl guards checking `in == io.Reader(os.Stdin)`.


