# Design Document: `ftpfast` & `ftpfastd` (Pure-Go Standard-FTP Multipart Transfer System)

**Date:** 2026-12-19  
**Status:** Approved  
**Size:** Full Project  

---

## 1. Intent and Why

Standard single-stream FTP/FTPS transfers struggle with large multi-gigabyte files over high-bandwidth or high-latency links: a single TCP connection under-utilizes available throughput, mid-transfer disconnects risk leaving truncated files on the destination server, and resuming lacks per-chunk cryptographic verification.

`ftpfast` and `ftpfastd` bring **S3-style multipart upload and range-download mechanics**—fixed-size part partitioning, parallel transfer workers, per-part SHA-256 checksums, persistent resume manifests, atomic final assembly/commit, and background orphan cleanup—**strictly to the standard FTP/FTPS protocol backed directly by the FTP server's local filesystem**, with **zero coupling to Amazon S3 or any cloud object store**.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- **Two pure-Go binaries (`cmd/ftpfastd` and `cmd/ftpfast`)** targeting Linux (`amd64`, `arm64`) and macOS (`arm64`, `amd64`) with `CGO_ENABLED=0` and **zero external Go module dependencies**.
- **Standard FTP/FTPS compliance (`RFC 959`, `RFC 2228`, `RFC 2389`, `RFC 2428`, `RFC 3659`):**
  - Core commands: `USER`, `PASS`, `QUIT`, `SYST`, `TYPE` (`I` default, `A` accepted), `PWD`, `CWD`, `CDUP`, `MKD`, `RMD`, `DELE`, `LIST`, `NLST`, `SIZE`, `MDTM`, `NOOP`, `FEAT`, `OPTS`, `PASV`, `EPSV`, `PORT`, `REST`, `ABOR`, `STOR`, `RETR`, `SITE`.
  - Explicit FTPS (`AUTH TLS`, `PBSZ 0`, `PROT P`) with TLS 1.2+ (TLS 1.3 preferred) on both control and data channels, blocking plaintext `PASS` unless `allow_plaintext_auth: true`.
- **Dual operating modes:**
  1. **Cooperating Client/Server Mode (`X-MP`):** `ftpfast` negotiates `X-MP` via `FEAT` and coordinates parallel multipart uploads (`SITE MPINIT`, `SITE MPPART`, `SITE MPCOMPLETE`, `SITE MPSTATUS`, `SITE MPABORT`) across `upload_concurrency` standard FTP/FTPS connections, and executes parallel range downloads across `download_concurrency` connections (`REST <offset>` + `RETR`).
  2. **Transparent Standard-Client & Legacy-Server Compatibility:**
     - Any standard third-party FTP client talking to `ftpfastd` can run plain `STOR`/`RETR`/`REST`/`ABOR`; `ftpfastd` stages incoming streams into parts behind the scenes, supports `REST <offset>` resume against staged parts, atomically renames into place on clean EOF, and cleans up staged data on `ABOR` or sweeper expiry.
     - When `ftpfast` talks to a third-party FTP server without `X-MP`, `put` falls back automatically to single-stream `STOR` (and `SIZE`+`REST` for `resume`), while `get` still runs parallel `REST`+`RETR` if `SIZE` and `REST STREAM` succeed (falling back to single-stream `RETR` otherwise).
- **Local filesystem storage & per-user isolation:** Files live directly on the server filesystem under `<storage.root_dir>/<namespace>/<prefix>/` with strict path normalization (`..` traversal blocked), `read_only` enforcement (`550`), and token-bucket upload/download rate limits.
- **Operational readiness:** Argon2id password verification, structured JSON logging, HTTP `/healthz` and `/metrics` endpoints exposing required counters, `SIGHUP` config reload, `SIGTERM` graceful connection drain, and hardened Linux `systemd` unit (`deploy/systemd/ftpfastd.service`).

### Non-Goals
- Implicit FTPS on port 990 (Explicit FTPS `AUTH TLS` is used per `docs/SPEC.md`).
- Server-to-server FXP transfers (data connections validate peer IP / passive binding).
- Distributed multi-node shared lock coordination (a single `ftpfastd` instance owns its `storage.root_dir` and `multipart.state_dir` on local/attached POSIX storage).

### Anti-Goals (Failure Conditions Even If Transfers Work)
- **Any S3/cloud dependency or protocol:** No AWS endpoints, SigV4 calls, buckets, or S3 HTTP APIs anywhere in code or config.
- **Any external dependency in `go.mod`:** Standard library only (`CGO_ENABLED=0`).
- **Non-atomic destination writes:** Incomplete, failed, or `ABOR`-ed uploads must never overwrite or leave half-written files at the target destination path.

---

## 3. Constraints

1. **Pure Go Standard Library (`CGO_ENABLED=0`):**
   - YAML configuration parser, RFC 9106 Argon2id + RFC 7693 BLAKE2b password verifier, token-bucket rate limiter, FTP/FTPS server & client, multipart staging engine, and JSON-backed client state store (`resume.db` + `manifest_dir`) are all implemented using Go's standard library only.
2. **Same-Volume Atomic Commit Requirement:**
   - During final assembly (`MPCOMPLETE` or single-stream `STOR` completion), parts staged in `multipart.state_dir` are assembled into a hidden temporary file inside the target directory (or `.ftpfast-tmp-*` in the destination directory) and `fsync` + `os.Rename`d onto the destination path, guaranteeing POSIX atomic replacement even when `state_dir` and `storage.root_dir` reside on different mount points.
3. **Part Size Bounds:**
   - Part sizes are clamped to `[5 MiB, 5 GiB]` with a `16 MiB` default (`16,777,216` bytes), except the final part of a file which may be `[0, part_size]` (`0` only for 0-byte empty files).

---

## 4. Approaches Considered

1. **Approach 1 (Selected by User): RFC 959 `SITE` Multipart Lifecycle (`X-MP`) + Parallel Standard `PASV`/`EPSV` `STOR` Streams**
   - Mirrors S3's `CreateMultipartUpload` / `UploadPart` / `CompleteMultipartUpload` / `AbortMultipartUpload` / `ListParts` lifecycle over standard FTP control verbs (`SITE MPINIT`, `SITE MPPART`, `SITE MPCOMPLETE`, `SITE MPABORT`, `SITE MPSTATUS`), transferring raw part payloads over standard `PASV`/`EPSV` + `STOR` data connections.
   - *Why selected:* Explicit `upload_id` isolation prevents collisions, supports inline per-part SHA-256 verification before persisting each part, keeps 100% standard FTP control/data wire framing through firewalls and FTPS, and cleanly coexists with standard third-party FTP clients.
2. **Approach 2 (Rejected): Implicit `ALLO` + Parallel `REST <offset>` + `STOR <path>`**
   - Kept `SITE` commands limited to `MPSTATUS` and `MPABORT`, inferring multipart uploads from concurrent `REST`+`STOR` sessions on the same path.
   - *Why rejected:* Lacks explicit `upload_id` session isolation when multiple clients target the same path, provides no inline per-part SHA-256 digest check on upload, and risks truncation bugs if misapplied to legacy FTP servers.

---

## 5. Architecture & Detailed Specification

### 5.1 Repository Layout (User/Spec Decision)

```text
ftpfast/
├── go.mod
├── Makefile
├── README.md
├── cmd/
│   ├── ftpfastd/         # Server daemon CLI (--config, --hash-password helper)
│   └── ftpfast/          # Client CLI (--config, subcommands: ls, get, put, rm, mkdir, resume, status, abort)
├── internal/
│   ├── auth/             # Pure-Go Argon2id + BLAKE2b verifier & hasher (builder addition under internal/)
│   ├── config/           # Pure-Go YAML subset parser, client & server config structs, validation & defaults
│   ├── ftp/              # FTP/FTPS server control/data engine, PASV/EPSV/PORT, X-MP commands, FTP client driver
│   ├── ratelimit/        # Context-aware token-bucket reader/writer wrappers (builder addition under internal/)
│   ├── multipart/        # Server & client multipart upload/download coordinators, ring buffer, orphan sweeper
│   ├── manifest/         # Atomic JSON manifest persistence, resume.db index, SHA-256 digest helpers
│   └── telemetry/        # Structured JSON/text logger, atomic metrics counters, /healthz & /metrics HTTP server
└── deploy/
    └── systemd/
        └── ftpfastd.service
```
*(Builder call: adding small focused subpackages `internal/auth` and `internal/ratelimit` alongside the five `internal/` packages listed in `docs/SPEC.md` keeps cryptographic and rate-limiting primitives isolated and unit-testable while preserving every required directory.)*

---

### 5.2 Configuration Schemas

#### Server Configuration (`/etc/ftpfast/ftpfastd.yaml`)
Replaces the S3-specific `storage` block from `docs/SPEC.md` with local filesystem storage settings (User Decision), while keeping all other `SPEC.md` sections intact:

```yaml
server:
  listen_addr: "0.0.0.0:2121"
  allow_plaintext_auth: false
  idle_timeout: "10m"
  max_connections: 512
  max_connections_per_ip: 32
  extensions:
    multipart_advertise: true
  tls:
    min_version: "1.2"          # "1.2" or "1.3"
    cert_file: "/etc/ftpfast/tls/server.crt"
    key_file: "/etc/ftpfast/tls/server.key"
  passive:
    nat_public_ip: ""
    port_min: 50000
    port_max: 50499

storage:
  root_dir: "/var/lib/ftpfast/data"   # Local filesystem root containing <namespace>/<prefix>/ trees
  sync_on_commit: true                # Builder call: fsync assembled file before atomic rename (default true)

multipart:
  default_part_size_mib: 16
  upload_concurrency: 16
  download_concurrency: 16
  slab_buffer_mib: 512
  spill_to_disk: true
  state_dir: "/var/lib/ftpfast/manifests"
  orphan_sweeper:
    enabled: true
    interval: "1h"
    max_age: "24h"
    dry_run: false

users:
  - username: "media-ingest"
    password_hash: "$argon2id$v=19$m=65536,t=3,p=4$<base64_raw_salt>$<base64_raw_hash>"
    namespace: "prod-media"
    prefix: "ingest/media-ingest"
    read_only: false
    max_upload_bps: 0
    max_download_bps: 0

telemetry:
  health_listen_addr: "127.0.0.1:9121"
  log_format: "json"
  log_level: "info"
```

#### Client Configuration (`~/.ftpfast.yaml`)
Matches `docs/SPEC.md` §4 verbatim:
- Supports `profile`, `connection` (`host`, `port`, `username`, `password_file`, `tls`, `tls_min_version`, `insecure_skip_verify`), `transfer` (`part_size_mib`, `upload_concurrency`, `download_concurrency`, `use_xmp_extensions`, `progress`), and `state` (`manifest_dir`, `db_path`).
- Builder call: CLI flags (`--host`, `--port`, `--user`, `--password-file`, `--tls/--no-tls`, `--insecure`, `--concurrency`, `--part-size-mib`, `--config`) may override `~/.ftpfast.yaml` values so `ftpfast` works both with and without a pre-existing config file, and `FTPFAST_PASSWORD` env var is supported as a fallback when `password_file` is unset (never passed on argv). `~` in paths expands to `os.UserHomeDir()`.

---

### 5.3 Authentication, Path Jail, and Rate Limiting

1. **Argon2id Authentication:**
   - Parses standard PHC strings: `$argon2id$v=19$m=<kib>,t=<time>,p=<lanes>$<raw_std_base64_salt>$<raw_std_base64_tag>`.
   - Constant-time comparison (`crypto/subtle.ConstantTimeCompare`).
   - `ftpfastd --hash-password` reads a password from stdin (or pipe) and outputs a `$argon2id$v=19$m=65536,t=3,p=4$...` hash so operators can provision `ftpfastd.yaml` without external tools (Builder call).
   - If `server.allow_plaintext_auth` is `false`, `PASS` before `AUTH TLS` returns `530 TLS required (use AUTH TLS)` and never evaluates credentials.
2. **Virtual Path & Chroot Jail Resolution:**
   - Each user's virtual root `/` maps to `<storage.root_dir>/<user.namespace>/<user.prefix>` (created on login if missing for writable users).
   - Every FTP path argument is resolved relative to the session's current virtual working directory (`cwd`, initially `/`), cleaned with `path.Clean("/" + joined)`, and joined onto the user's root directory.
   - `filepath.Rel(userRoot, candidate)` (plus `os.Lstat` / symlink escape prevention so symlinks inside the root cannot point outside `userRoot`) ensures any escape attempt returns `550 Access denied`.
   - `read_only: true` users receive `550 Permission denied (read-only)` on `STOR`, `MKD`, `RMD`, `DELE`, `SITE MPINIT`, `SITE MPPART`, `SITE MPCOMPLETE`, and `SITE MPABORT`.
3. **Connection & Rate Limits:**
   - Global `max_connections` and per-remote-IP `max_connections_per_ip` enforced at `Accept()` time (`421 Too many connections` when exceeded).
   - Idle control sessions without an active data transfer time out after `server.idle_timeout` (`421 Idle timeout`).
   - `max_upload_bps` / `max_download_bps` (`> 0`) apply a shared **per-user** or **per-stream** token bucket: per `docs/SPEC.md` §5 ("apply per-stream token-bucket rate limits (`max_upload_bps`, `max_download_bps`)"), each active data transfer stream wraps its `net.Conn` in a token-bucket `io.Reader` / `io.Writer` capped at `max_upload_bps` / `max_download_bps` bytes/sec.

---

### 5.4 FTP/FTPS Control Plane & `X-MP` Protocol Wire Specification

#### `FEAT` Advertisement
```text
211-Features:
 AUTH TLS
 PBSZ
 PROT
 PASV
 EPSV
 SIZE
 MDTM
 REST STREAM
 UTF8
 TVFS
 X-MP INIT;PART;COMPLETE;STATUS;ABORT
211 End
```
*(When `server.extensions.multipart_advertise` is `false`, the `X-MP` line is omitted and `SITE MP*` commands return `502 Command not implemented`.)*

#### Data Channel Security
- After `AUTH TLS`, if `PROT P` has been negotiated (required before data transfer when `allow_plaintext_auth: false`, returning `521 Data connection cannot be opened with this PROT setting` if `PROT P` wasn't set), passive and active data sockets perform a server-side `tls.Server` handshake using the same TLS config.
- Passive listener ports allocate exclusively from `[passive.port_min, passive.port_max]` via an in-process port allocator mutex. `PASV` uses `passive.nat_public_ip` if configured, else the control connection's local IPv4 address; `EPSV` returns `(|||<port>|)`.

#### `X-MP` Control Commands (Cooperating Mode)

All `<path>` arguments in `SITE MP*` allow spaces when last on the line or URL/percent-encoded if containing spaces alongside trailing args; to make paths with spaces unambiguous (Builder call), `<path>` is always the **final** argument in every `SITE MP*` command:

1. **`SITE MPINIT <part_size_bytes> <total_size_bytes> <virtual_path>`**
   - Validates write permission, clamps/verifies `part_size_bytes` in `[5242880, 5368709120]` (`5 MiB`–`5 GiB`, or accepts `0` to request server `default_part_size_mib`), and checks `total_size_bytes >= 0`.
   - If an active unexpired multipart upload already exists for `<user + virtual_path>` with matching `part_size` and `total_size`, reuses it (idempotent resume); if `part_size` or `total_size` differs, aborts the stale one and creates a fresh `upload_id` (`mp-<16-hex-random>`).
   - Creates staging directory `<state_dir>/<upload_id>/` and persists `manifest.json`.
   - **Response:** `200 MPINIT upload_id=<id> part_size=<bytes> total_size=<bytes>`

2. **`SITE MPPART <upload_id> <part_number> <expected_size> <sha256_hex>`**
   - Arms the current FTP control session so the **immediately following `STOR`** command writes part `<part_number>` (`1`-indexed, `1..100000`) for `<upload_id>` instead of a standalone file.
   - Validates that `<upload_id>` belongs to the authenticated user, is still active, and `<expected_size>` matches `part_size` (or remaining tail bytes for the final part).
   - **Response:** `200 MPPART armed upload_id=<id> part=<n>`
   - **Subsequent `PASV`/`EPSV` + `STOR <any-or-virtual-path>`:**
     - Streams incoming bytes to `<state_dir>/<upload_id>/part.<06d>.tmp`, computing `crypto/sha256` on the fly and enforcing exact `<expected_size>`.
     - If byte count or SHA-256 mismatches: deletes `.tmp` file and returns `550 Part digest or size mismatch`.
     - If valid: atomically renames `.tmp` -> `part.<06d>`, records `{part_number, offset, size, digest: "sha256:<hex>", uploaded: true}` in the server manifest (protected by a per-`upload_id` mutex + atomic temp-write/rename), increments `ftpfast_parts_uploaded_total` and `ftpfast_bytes_transferred_total`, clears the armed `MPPART` state, and returns `226 Part <n> stored (<sha256_hex>)`.

3. **`SITE MPCOMPLETE <upload_id>`**
   - Acquires the upload lock, verifies every expected part covering `[0, total_size)` is present and `uploaded == true` in sorted `part_number` order (for `total_size == 0`, requires 0 parts and creates an empty file).
   - Ensures parent directories exist under `<userRoot>`, creates `<dest_dir>/.ftpfast-commit-<upload_id>.tmp`, copies each `part.<06d>` sequentially into the temp file (re-verifying part file byte lengths), calls `fsync` (when `sync_on_commit: true`), and atomically `os.Rename`s onto the final destination path.
   - Removes `<state_dir>/<upload_id>/` and deletes the in-memory/on-disk server manifest.
   - **Response:** `200 MPCOMPLETE upload_id=<id> size=<total_size> sha256=<overall_or_manifest_digest>` (or `550 Incomplete parts: missing [...]`).

4. **`SITE MPSTATUS <virtual_path>`**
   - Looks up the active multipart upload for `<user + virtual_path>`.
   - If none exists: `450 No active multipart upload for path`
   - If active: returns single-line JSON after `200 MPSTATUS ` containing `{"upload_id":"...","remote_path":"...","total_size":...,"part_size":...,"completed_parts":[1,2,4],"contiguous_offset":33554432,"parts":[...]}` satisfying `docs/SPEC.md` §2 ("active upload ID, part size, completed part numbers, byte offset").

5. **`SITE MPABORT <virtual_path>`**
   - Looks up the active multipart upload for `<user + virtual_path>` (also accepts `upload_id=<id>` if no path match).
   - Cancels any in-flight part upload contexts for that `upload_id`, deletes `<state_dir>/<upload_id>/`, clears manifest state, and increments `ftpfast_multipart_aborts_total`.
   - **Response:** `200 MPABORT aborted upload_id=<id>` (or `450 No active multipart upload for path`).

---

### 5.5 Transparent Standard-Client Mode (`STOR`, `RETR`, `REST`, `ABOR`)

1. **Standard `STOR <path>` (without `SITE MPPART`):**
   - Initiates or resumes an internal server-side multipart session for `<user + virtual_path>` using `default_part_size_mib`.
   - **Unknown-size streams & slab buffering (`docs/SPEC.md` §3):** Reads from the FTP data stream into slabs of `part_size` bytes (bounded in memory by `slab_buffer_mib` across a worker pool of `upload_concurrency` part writers, spilling to `<state_dir>/<upload_id>/` when `spill_to_disk: true`). Each completed slab is hashed (SHA-256), written as `part.<06d>`, and recorded in the server manifest immediately as it arrives!
   - **If interrupted mid-stream (network drop / timeout without `ABOR`):** Completed `part.<06d>` files and the manifest remain in `<state_dir>/<upload_id>/` (until resumed or swept by the orphan sweeper). The target destination file is untouched.
   - **On `REST <offset>` followed by `STOR <path>`:**
     - If an active server-side multipart session exists for `<path>` whose completed contiguous parts reach `>= offset`: `ftpfastd` retains full parts strictly below `offset / part_size`, preserves the prefix `[0, offset % part_size)` of the boundary part, and continues staging incoming bytes from `offset` onward, committing atomically on clean EOF!
     - If no active multipart session exists, `offset > 0`, and `<path>` already exists on disk with `size >= offset`: copies `[0, offset)` from the existing file into staged parts first so the resumed `STOR` remains atomic and crash-safe.
   - **On `ABOR` during `STOR`:** Cancels the active transfer context immediately, aborts and deletes the staged `<state_dir>/<upload_id>/` directory (zero orphaned parts per Acceptance Criterion 2), increments `ftpfast_multipart_aborts_total`, and sends `426 Transfer aborted` + `226 Abort successful`.

2. **Standard & Range `RETR <path>` (with `REST <offset>`):**
   - Resolves target file length (`total`). Validates `0 <= offset <= total`.
   - Splits `[offset, total - 1]` into `default_part_size_mib` byte ranges, dispatches up to `download_concurrency` concurrent disk range readers (`os.File.ReadAt`), and feeds an **ordered reassembly ring buffer** (bounded by `slab_buffer_mib`) that writes contiguous bytes to the FTP data connection in order (`docs/SPEC.md` §3).
   - Cancels all worker goroutines immediately if the client closes the data socket early (e.g., when a parallel download worker finishes reading its `part_size` range) or sends `ABOR` on the control socket.

3. **Background Orphan Sweeper:**
   - Runs every `multipart.orphan_sweeper.interval` (when `enabled: true`).
   - Scans both in-memory active registry and `<state_dir>/*/manifest.json` on disk (recovering knowledge of crashed/pre-restart uploads).
   - Any upload with no active transfer lock whose `updated_at` is older than `max_age` is logged; if `dry_run: false`, its staging directory and manifest are removed and `ftpfast_multipart_aborts_total` is incremented.

---

### 5.6 Client CLI (`cmd/ftpfast`) & Local Manifest State

#### Subcommands & Arguments (Builder call on exact CLI ergonomics matching `docs/SPEC.md` §4)
- `ftpfast ls [remote_path]` — lists directory entries (`LIST`).
- `ftpfast get <remote_path> [local_path]` — parallel range download (`SIZE` + `download_concurrency` FTP sessions issuing `REST <offset>` + `RETR`, writing chunks to `<local_path>.ftpfast.part` via `WriteAt` + local download resume state, verifying total size, and atomically renaming to `<local_path>`).
- `ftpfast put <local_path> <remote_path>` — computes part plan (`part_size_mib`), creates/updates local manifest in `state.manifest_dir` and index entry in `state.db_path`, runs `SITE MPINIT`, fans out parts across a pool of `upload_concurrency` reusable authenticated FTPS control connections (`SITE MPPART` + `PASV`/`EPSV` + `STOR`) with jittered exponential backoff retries (`3` attempts per part, base `200ms`, max `5s`), marks each part `uploaded: true` in the local manifest, runs `SITE MPCOMPLETE`, and marks/removes active resume state on completion.
- `ftpfast resume [local_path_or_upload_id] [remote_path]` — loads unfinished upload/download from `state.db_path` / `state.manifest_dir` (if no args, resumes all incomplete transfers or the single incomplete transfer; if path/id given, resumes that transfer). Reconciles local manifest against `SITE MPSTATUS <remote_path>` so only parts missing on the server (or whose local file slice digest changed) are uploaded, then calls `SITE MPCOMPLETE`.
- `ftpfast status [remote_path]` — queries `SITE MPSTATUS <remote_path>` (and/or lists local unfinished manifests from `resume.db` when `<remote_path>` is omitted).
- `ftpfast abort <remote_path>` — calls `SITE MPABORT <remote_path>` and purges the corresponding local manifest and `resume.db` entry.
- `ftpfast rm <remote_path>` — deletes remote file (`DELE`, or `RMD` with `-d` / fallback if directory).
- `ftpfast mkdir <remote_path>` — creates remote directory (`MKD`, supporting `-p` parent creation).

#### Exit Codes (`docs/SPEC.md` §4)
- `0`: Success
- `1`: Config, CLI usage, TLS setup, or authentication error
- `2`: Network, FTP protocol, digest verification, or storage/transfer error
- `3`: Transfer aborted (`SIGINT`/`SIGTERM` cleanly cancels transfer and exits `3`, or explicit `abort` state)

#### Local Manifest & `resume.db` Schema
- Each upload writes `<manifest_dir>/<upload_id>.json` matching the exact JSON schema in `docs/SPEC.md` §4 (`upload_id`, `remote_path`, `local_path`, `total_size`, `part_size`, `parts[{part_number, offset, size, digest, uploaded}]`, `updated_at`).
- `state.db_path` (`~/.local/share/ftpfast/resume.db`) is an atomic pure-Go JSON database file (`{"version":1,"transfers":{...}}`, written via temp file + `os.Rename` with file locking) indexing `(profile, local_path, remote_path) -> manifest_file, direction, upload_id, status, updated_at`.

---

### 5.7 Telemetry, Signals, and Deployment

- **HTTP Telemetry (`telemetry.health_listen_addr`, default `127.0.0.1:9121`):**
  - `GET /healthz`: returns `200 OK` with `{"status":"ok","active_connections":N,"active_uploads":M,"uptime_seconds":S}` (`503` while draining on `SIGTERM`).
  - `GET /metrics`: Prometheus text exposition format including:
    - `ftpfast_parts_uploaded_total`
    - `ftpfast_multipart_aborts_total`
    - `ftpfast_bytes_transferred_total` (and labeled breakdown `direction="upload"|"download"`, plus `ftpfast_active_connections` gauge).
- **Signals (`cmd/ftpfastd`):**
  - `SIGHUP`: reloads `ftpfastd.yaml` atomically (updating `users`, rate limits, `allow_plaintext_auth`, TLS certificate pair, and orphan sweeper parameters for new sessions without dropping active transfers).
  - `SIGTERM` / `SIGINT`: marks `/healthz` draining, stops accepting new FTP connections, waits up to graceful drain timeout (`40s`, inside `systemd`'s `TimeoutStopSec=45s`) for in-flight commands to finish or cleanly abort, shuts down telemetry HTTP server, and exits `0`.
- **Build & `systemd`:**
  - `deploy/systemd/ftpfastd.service` matches `docs/SPEC.md` §6 verbatim.
  - `Makefile` provides `vet`, `test`, `build` (`bin/ftpfast` and `bin/ftpfastd` with `CGO_ENABLED=0`), and `cross` (`dist/ftpfast-{linux,darwin}-{amd64,arm64}` and `dist/ftpfastd-{linux,darwin}-{amd64,arm64}`).

---

## 6. What Is Left to the Builder

- Internal struct/interface boundaries within `internal/*` packages, buffer pooling (`sync.Pool`), and progress-bar terminal rendering formatting (`transfer.progress: true` on TTY stderr).
- Exact YAML parser implementation details (as long as it parses every construct in `docs/SPEC.md` client and server YAML schemas—indentation-nested maps, lists of maps `- key: val`, quoted/unquoted strings, ints, bools, inline/line `#` comments—and returns clear line-numbered syntax errors).
- Test harness organization (unit tests per `internal/*` package plus end-to-end integration tests spinning up an in-process FTPS `ftpfastd` and exercising `ftpfast` parallel uploads, interrupted resume, `ABOR` zero-orphan guarantee, orphan sweeper, rate limits, chroot escape blocking, `read_only` `550` checks, and `/healthz` + `/metrics` verification).
