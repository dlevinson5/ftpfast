# Updated Specifications: `ftpfast` & `ftpfastsrv` (v1.1)

**Target Platforms:** Linux (`amd64`, `arm64`), macOS (`arm64`, `amd64`) — compiled from Go source  
**Scope:** Consolidated specification covering client/server architecture, FTP/FTPS control extensions, multipart transfer mechanics (using the S3-style multipart upload/download method), config schemas, resume manifests, and Linux `systemd` deployment.

---

## 1. Architecture & Repository Layout

Client SDKs for Go, Node.js (TypeScript) and .NET (C#) are specified separately in [CLIENT_API_SPEC.md](CLIENT_API_SPEC.md) and live in `clients/`.

Two binaries built from one Go 1.22+ module:
* `ftpfastsrv` — FTP/FTPS daemon backed by a multipart object storage engine.
* `ftpfast` — CLI client supporting standard FTP/FTPS workflows and optional multipart-aware resume/control.

```text
ftpfast/
├── go.mod
├── cmd/
│   ├── ftpfastsrv/
│   └── ftpfast/
├── src/
│   ├── config/
│   ├── ftp/          # Control parser, PASV/EPSV, FTPS, FEAT/SITE X-MP
│   ├── multipart/    # Multipart uploader, range downloader, orphan sweeper
│   ├── manifest/     # Resume/part state & checksums
│   └── telemetry/    # Structured JSON logs, healthz, metrics
└── deploy/
    └── systemd/
        └── ftpfastsrv.service
```

### Operating Modes
1. **Transparent Server-Side Bridge (Default):** Standard FTP clients issue `STOR`/`RETR`/`REST`/`ABOR`; `ftpfastsrv` handles multipart part assembly, byte-range reads, and commit/abort behind the scenes.
2. **Cooperating Client/Server Mode (Optional):** `ftpfast` negotiates `X-MP` in `FEAT` to query/abort in-flight uploads and reconcile local resume manifests while keeping storage credentials server-side.

---

## 2. FTP/FTPS Control Plane & Extensions

* **Core Commands:** `USER`, `PASS`, `QUIT`, `SYST`, `TYPE` (`I` default, `A` optional), `PWD`, `CWD`, `CDUP`, `MKD`, `RMD`, `DELE`, `RNFR`, `RNTO`, `LIST`, `NLST`, `SIZE`, `MDTM`, `NOOP`, `FEAT`, `OPTS`, `PASV`, `EPSV`, `PORT`, `REST`, `ABOR`, `STOR`, `RETR`.
* **Transport Security:** Explicit FTPS (`AUTH TLS`, `PBSZ 0`, `PROT P`), TLS 1.2+ (1.3 preferred). Plaintext `PASS` is blocked unless `allow_plaintext_auth: true`.
* **NAT & Passive Ports:** Configurable `passive.port_min`–`port_max` and `passive.nat_public_ip`.
* **Multipart Extensions (`X-MP`):**
  * `SITE MPSTATUS <path>` — active upload ID, part size, completed part numbers, byte offset.
  * `SITE MPABORT <path>` — aborts the multipart upload and clears manifest state.

---

## 3. Multipart Transfer Engine (`src/multipart`)

### Uploads (`STOR` / `REST`)
1. Normalize virtual path against user home_dir (reject traversal outside scope).
2. Initiate a multipart upload using the S3-style multipart upload/download method with configured encryption-at-rest and persist a manifest (`upload_id`, `key`, `part_size`, `parts[]`).
3. Partition into `part_size` slabs (default `16 MiB`, clamped to `5 MiB`–`5 GiB`); coalesce unknown-size streams into bounded buffers/spill slabs.
4. Dispatch parts across `upload_concurrency` workers with per-part checksums and jittered exponential backoff retries.
5. Finalize with sorted part numbers and digests; on `REST <offset>`, reconcile server part state and re-upload only incomplete/unaligned parts.

### Downloads (`RETR` / `REST`) & Cleanup
* Resolve object length, split `[offset, total-1]` into `download_part_size` ranges (default `16 MiB`), fetch concurrently, and write contiguous bytes via an ordered reassembly ring buffer.
* Cancel in-flight contexts immediately on `ABOR`.
* Run a background orphan sweeper (`max_age`, optional `dry_run`) to abort stale multipart uploads.

---

## 4. Client Spec & Options

* **Subcommands:** `ls`, `get`, `put`, `cp`, `mv`, `rm`, `mkdir`, `resume`, `status`, `abort`, `shell`. `cp`/`mv` and `ls`/`rm` also accept `ftp://[user[:pass]@]host[:port]/path` URLs.
* **Configuration:** command-line options only; there is no client config file. Unspecified options use the defaults below; `--show-config` prints the effective values.
* **Exit Codes:** `0` success, `1` config/auth error, `2` transfer/storage error, `3` aborted.

| Option | Default |
|--------|---------|
| `--host` / `--port` | `127.0.0.1` / `2121` |
| `--user`, `--password`, `--password-file`, `FTPFAST_PASSWORD` | none |
| `--tls` / `--no-tls` | explicit FTPS on |
| `--tls-min-version` | `1.2` |
| `--insecure` | off (certificate verified) |
| `--part-size-mib` | `16` (5..5120) |
| `--concurrency`, `--upload-concurrency`, `--download-concurrency` | `16` |
| `--no-multipart`, `--no-xmp` | off |
| `--no-progress` | off (progress bar shown) |
| `--state-dir` | `<os temp dir>/ftpfast-<uid>` (manifests in `manifests/`, database `resume.db`) |
| `--profile` | `default` |

### Resume Manifest Record Schema
```json
{
  "upload_id": "mp-9f8e7d6c",
  "remote_path": "/ingest/media-ingest/master.mov",
  "local_path": "/Volumes/RAID/master.mov",
  "total_size": 10737418240,
  "part_size": 16777216,
  "parts": [
    { "part_number": 1, "offset": 0, "size": 16777216, "digest": "sha256:...", "uploaded": true }
  ],
  "updated_at": "2026-12-19T23:00:00Z"
}
```

---

## 5. Server Config (`/etc/ftpfast/ftpfastsrv.yaml`) & Access Rules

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
    min_version: "1.2"
    cert_file: "/etc/ftpfast/tls/server.crt"
    key_file: "/etc/ftpfast/tls/server.key"
  passive:
    nat_public_ip: ""
    port_min: 50000
    port_max: 50499

storage:
  endpoint: "https://storage.internal.example"
  region: "us-east-1"
  path_style: false
  encryption: "AES256"
  kms_key_ref: ""
  credentials_source: "env"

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
    password_hash: "$argon2id$v=19$m=65536,t=3,p=4$replace_with_hash"
    home_dir: "prod-media/ingest/media-ingest"
    read_only: false
    max_upload_bps: 0
    max_download_bps: 0

telemetry:
  health_listen_addr: "127.0.0.1:9121"
  log_format: "json"
  log_level: "info"
```

* **Path & Auth Rules:** Normalize paths with `path.Clean`, deny `..` escapes outside `<home_dir>/`, enforce `550` on write/abort commands for `read_only: true` users, and apply per-stream token-bucket rate limits (`max_upload_bps`, `max_download_bps`).

---

## 6. Build & Linux `systemd` Deployment

```bash
# Build from source (examples)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/ftpfastsrv ./cmd/ftpfastsrv
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o dist/ftpfast ./cmd/ftpfast
```

```ini
[Unit]
Description=ftpfastsrv FTP/FTPS Multipart Transfer Daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=ftpfast
Group=ftpfast
EnvironmentFile=-/etc/default/ftpfastsrv
ExecStart=/usr/local/bin/ftpfastsrv --config /etc/ftpfast/ftpfastsrv.yaml
ExecReload=/bin/kill -HUP $MAINPID
KillMode=mixed
KillSignal=SIGTERM
TimeoutStopSec=45s
Restart=on-failure
RestartSec=5s

LimitNOFILE=65536
TasksMax=8192

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
ReadWritePaths=/var/lib/ftpfast
ReadOnlyPaths=/etc/ftpfast

[Install]
WantedBy=multi-user.target
```

---

## 7. Acceptance Criteria

1. Multi-gigabyte (`> 5 GiB`) upload and download across macOS and Linux with `REST` resume after an interrupted transfer.
2. Zero orphaned multipart uploads after `ABOR` and after orphan-sweeper execution.
3. Verified `systemd` boot startup, clean `SIGTERM` drain, chroot isolation, and `/healthz` + counter updates (`ftpfast_parts_uploaded_total`, `ftpfast_multipart_aborts_total`, `ftpfast_bytes_transferred_total`).