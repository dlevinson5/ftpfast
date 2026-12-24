# ftpfast

**Fast, resumable, multi-gigabyte file transfers over plain FTP/FTPS.**

`ftpfast` brings the S3-style multipart upload/download model (fixed-size parts, parallel workers, per-part SHA-256 checksums, resume manifests, atomic commit, orphan cleanup) to the **standard FTP protocol** to improve large file transfer speeds. By using multipart uploads transfers tend to be faster for larger files (local testing was ~40% faster) while leveraging the simplicity and commonality of the FTP protocol. Everything runs over normal FTP/FTPS control and `PASV`/`EPSV`/`PORT` data connections between your machine and the FTP server adding "MPINIT", "MPPART", "MPSTATUS", and "MPCOMPLETE" multi-part transfer verbs. 

The repo builds two binaries:

| Binary | Role |
|--------|------|
| `ftpfastsrv` | FTP/FTPS server. Stores files on its local filesystem, stages uploads as numbered parts, and commits them atomically. |
| `ftpfast` | CLI client. Splits files into parts and moves them across many parallel FTPS connections, with resume, status, and abort. |

Both are 100% pure Go (standard library only, `CGO_ENABLED=0`, no external dependencies). They build as static binaries for Linux and macOS on `amd64` and `arm64`.

---

## How it works

```mermaid
sequenceDiagram
    participant C as ftpfast (client)
    participant S as ftpfastsrv (server)
    C->>S: FEAT  (server advertises X-MP)
    C->>S: SITE MPINIT <part_size> <total_size> <path>
    S-->>C: 200 upload_id=mp-...
    par N parallel FTPS sessions
        C->>S: SITE MPPART <id> <n> <size> <sha256>
        C->>S: EPSV + STOR  (part n bytes)
        S-->>C: 226 Part n stored (digest verified)
    end
    C->>S: SITE MPCOMPLETE <id>
    S-->>C: 200 size=... sha256=...  (atomic rename into place)
```

- **Uploads:** each part is SHA-256-verified before the server keeps it. The destination file only appears after every part is present. Interrupted or aborted uploads never leave a half-written file behind.
- **Downloads:** the client splits the file into byte ranges and fetches them concurrently using standard `REST <offset>` + `RETR`.
- **Resume:** the client keeps a local manifest. `ftpfast resume` asks the server which parts it already has (`SITE MPSTATUS`) and re-sends only the missing ones, plus any part whose local bytes changed since the interruption.
- **Compatibility:**
  - Any regular FTP client (FileZilla, `lftp`, `curl`) can use `ftpfastsrv` with plain `STOR`/`RETR`/`REST`/`ABOR`. The server still stages and commits atomically behind the scenes.
  - `ftpfast` also works against ordinary FTP servers. Uploads fall back to single-stream `STOR`, and downloads still run in parallel when the server supports `REST STREAM`.

---

## Quick install

**Client only** (Linux or macOS):

```sh
curl -fsSL https://raw.githubusercontent.com/dlevinson5/ftpfast/main/install.sh | sh
```

**Client + server** (on Linux this also creates the `ftpfast` user and directories, a sample config, and the systemd unit; on macOS it installs both binaries and prints the [macOS setup](#server-setup-macos) steps):

```sh
curl -fsSL https://raw.githubusercontent.com/dlevinson5/ftpfast/main/install.sh | sh -s -- --server
```

Installer options: `--version v1.2.3`, `--prefix ~/.local/bin`, `--client-only`. You can also set the environment overrides `FTPFAST_REPO`, `FTPFAST_VERSION`, and `FTPFAST_PREFIX`.

> The installer downloads release assets named `ftpfast-<os>-<arch>` and `ftpfastsrv-<os>-<arch>`, which is exactly what `make cross` writes to `dist/`.

### Build from source

Requires Go 1.26+ (`go.mod` targets `go 1.27`).

```sh
git clone https://github.com/dlevinson5/ftpfast.git
cd ftpfast
make test      # go vet + race-enabled tests
make build     # -> bin/ftpfast, bin/ftpfastsrv
make cross     # -> dist/ftpfast{,d}-{linux,darwin}-{amd64,arm64} and windows-amd64.exe
sudo install -m 0755 bin/ftpfast bin/ftpfastsrv /usr/local/bin/
```

On macOS, if `/usr/local/bin` doesn't exist yet (common on Apple Silicon), create it first with `sudo mkdir -p /usr/local/bin`, or install somewhere on your `PATH` such as `~/.local/bin`. The release assets are `darwin-arm64` for Apple Silicon and `darwin-amd64` for Intel Macs, and the installer picks the right one.

---

## Server setup

This section covers Linux with systemd. For macOS, jump to [Server setup (macOS)](#server-setup-macos).

### 1. Create the service account and directories

The `--server` installer does this for you on Linux.

```sh
sudo useradd --system --home-dir /var/lib/ftpfast --shell /usr/sbin/nologin ftpfast
sudo mkdir -p /etc/ftpfast/tls /var/lib/ftpfast/data /var/lib/ftpfast/manifests
sudo chown -R ftpfast:ftpfast /var/lib/ftpfast
```

Keep `storage.root_dir` and `multipart.state_dir` on local or attached POSIX storage.

### 2. Install a TLS certificate

Explicit FTPS (`AUTH TLS`) is required by default. Use a real certificate, for example from Let's Encrypt, or generate a self-signed one for testing:

```sh
sudo openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
  -subj "/CN=files.example.com" \
  -keyout /etc/ftpfast/tls/server.key -out /etc/ftpfast/tls/server.crt
sudo chown root:ftpfast /etc/ftpfast/tls/server.key && sudo chmod 0640 /etc/ftpfast/tls/server.key
```

### 3. Create password hashes

Passwords are stored as Argon2id hashes. `ftpfastsrv` generates them itself, with no extra tools:

```sh
printf '%s' 'S3cret-Passw0rd' | ftpfastsrv --hash-password
# $argon2id$v=19$m=65536,t=3,p=4$...$...
```

### 4. Write `/etc/ftpfast/ftpfastsrv.yaml`

Start from [deploy/ftpfastsrv.example.yaml](deploy/ftpfastsrv.example.yaml):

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
    nat_public_ip: ""          # set to your public IPv4 if behind NAT
    port_min: 50000
    port_max: 50499

storage:
  root_dir: "/var/lib/ftpfast/data"
  sync_on_commit: true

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
    password_hash: "$argon2id$v=19$m=65536,t=3,p=4$...$..."
    home_dir: "prod-media/ingest/media-ingest"
    read_only: false
    max_upload_bps: 0
    max_download_bps: 0

telemetry:
  health_listen_addr: "127.0.0.1:9121"
  log_format: "json"
  log_level: "info"
```

Key settings:

| Setting | Meaning |
|---------|---------|
| `allow_plaintext_auth` | When `false`, `PASS` before `AUTH TLS` gets `530`, and data transfers without `PROT P` get `521`. |
| `passive.port_min` / `port_max` | Range used for `PASV`/`EPSV` data listeners. Open this range plus `listen_addr`'s port in your firewall. |
| `passive.nat_public_ip` | IPv4 address advertised in `PASV` replies when the server sits behind NAT. |
| `storage.root_dir` | Each user is jailed to their `home_dir` under it (`<root_dir>/<home_dir>/`). `..` traversal and symlink escapes get `550`. |
| `multipart.default_part_size_mib` | Part size for server-side staging. Clamped to 5 MiB to 5 GiB. |
| `multipart.slab_buffer_mib` | Upper bound on memory used by in-flight upload slabs and the download reassembly buffer. |
| `orphan_sweeper` | Periodically deletes staged uploads idle longer than `max_age`. Use `dry_run: true` to only log them. |
| `users[].home_dir` | Required. The user's home directory, relative to `storage.root_dir` (for example `ingest/media-ingest`). It appears as `/` to the user, who cannot leave it. Give each user a different `home_dir` to keep their files separate. |
| `users[].read_only` | Write commands (`STOR`, `MKD`, `RMD`, `DELE`, `SITE MP*`) return `550`. |
| `users[].max_upload_bps` / `max_download_bps` | Per-stream token-bucket limit in bytes/sec. `0` means unlimited. |

### 5. Run it

**With systemd** (unit in [deploy/systemd/ftpfastsrv.service](deploy/systemd/ftpfastsrv.service)):

```sh
sudo install -m 0644 deploy/systemd/ftpfastsrv.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now ftpfastsrv
sudo systemctl reload ftpfastsrv     # SIGHUP: reload users, TLS cert, limits without dropping transfers
journalctl -u ftpfastsrv -f
```

On `SIGTERM`, the server marks `/healthz` as draining, stops accepting new connections, and waits up to 40 seconds for in-flight transfers before exiting.

**In the foreground:**

```sh
ftpfastsrv --config /etc/ftpfast/ftpfastsrv.yaml
```

### 6. Health and metrics

```sh
curl -s http://127.0.0.1:9121/healthz    # {"status":"ok",...}; returns 503 while draining
curl -s http://127.0.0.1:9121/metrics    # Prometheus text format
```

Exported metrics include `ftpfast_parts_uploaded_total`, `ftpfast_multipart_aborts_total`, `ftpfast_bytes_transferred_total`, `ftpfast_active_connections`, and `ftpfast_active_uploads`.

---

## Server setup (Windows Server 2019)

`ftpfastsrv` and `ftpfast` build for `windows/amd64` (`make cross` writes `dist/ftpfastsrv-windows-amd64.exe` and `dist/ftpfast-windows-amd64.exe`). `ftpfastsrv` is a console program, not a native Windows service, so these steps run it from a **scheduled task** that starts at boot as `SYSTEM` and restarts on failure. Run every command below in an **elevated PowerShell** (Run as administrator).

> The Windows build is cross-compiled and vet-checked, but this repository's tests have only been run on Linux and macOS. Try it with a test account before relying on it.

### 1. Install the binaries and create directories

Copy `ftpfastsrv-windows-amd64.exe` from your release or `dist/` folder to the server, then:

```powershell
New-Item -ItemType Directory -Force C:\ftpfast\tls, C:\ftpfast\data, C:\ftpfast\state, C:\ftpfast\logs | Out-Null
Copy-Item .\ftpfastsrv-windows-amd64.exe C:\ftpfast\ftpfastsrv.exe
Copy-Item .\ftpfast-windows-amd64.exe  C:\ftpfast\ftpfast.exe     # optional client
```

Keep `data` and `state` on a local NTFS volume. Do not put them on a network share.

### 2. Install a TLS certificate

Explicit FTPS is required by default. Use a real certificate exported as PEM files (`server.crt` and an unencrypted `server.key`), or create a self-signed one for testing with `openssl`. Git for Windows ships one, or you can generate the pair on another machine and copy it over:

```powershell
& "C:\Program Files\Git\usr\bin\openssl.exe" req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 `
  -subj "/CN=files.example.com" -keyout C:\ftpfast\tls\server.key -out C:\ftpfast\tls\server.crt
```

Restrict the key to administrators and `SYSTEM`:

```powershell
icacls C:\ftpfast\tls\server.key /inheritance:r /grant:r "SYSTEM:(R)" "Administrators:(R)"
```

### 3. Create password hashes

```powershell
'S3cret-Passw0rd' | C:\ftpfast\ftpfastsrv.exe --hash-password
# $argon2id$v=19$m=65536,t=3,p=4$...$...
```

Use ASCII passwords here: Windows PowerShell 5.1 pipes text to programs as ASCII.

### 4. Write `C:\ftpfast\ftpfastsrv.yaml`

The format is the same as the [Linux config](#4-write-etcftpfastftpfastsrvyaml). Write Windows paths with **forward slashes** in double quotes (`"C:/ftpfast/data"`), which avoids YAML backslash escapes:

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
    cert_file: "C:/ftpfast/tls/server.crt"
    key_file: "C:/ftpfast/tls/server.key"
  passive:
    nat_public_ip: ""          # set to the server's public IPv4 if behind NAT
    port_min: 50000
    port_max: 50499

storage:
  root_dir: "C:/ftpfast/data"
  sync_on_commit: true

multipart:
  default_part_size_mib: 16
  upload_concurrency: 16
  download_concurrency: 16
  slab_buffer_mib: 512
  spill_to_disk: true
  state_dir: "C:/ftpfast/state"
  orphan_sweeper:
    enabled: true
    interval: "1h"
    max_age: "24h"
    dry_run: false

users:
  - username: "media-ingest"
    password_hash: "$argon2id$v=19$m=65536,t=3,p=4$...$..."
    home_dir: "prod-media/ingest/media-ingest"    # relative to root_dir, use forward slashes
    read_only: false

telemetry:
  health_listen_addr: "127.0.0.1:9121"
  log_format: "json"
  log_level: "info"
```

Check it in the foreground first (Ctrl-C stops it):

```powershell
C:\ftpfast\ftpfastsrv.exe --config C:\ftpfast\ftpfastsrv.yaml
```

### 5. Open the firewall

Allow the control port and the passive data range from `passive.port_min` to `port_max`:

```powershell
New-NetFirewallRule -DisplayName "ftpfastsrv control" -Direction Inbound -Protocol TCP -LocalPort 2121 -Action Allow
New-NetFirewallRule -DisplayName "ftpfastsrv passive" -Direction Inbound -Protocol TCP -LocalPort 50000-50499 -Action Allow
```

If the server is in a cloud VM or behind NAT, also open those ports in the cloud security group and set `passive.nat_public_ip`.

### 6. Run it at boot

```powershell
$action  = New-ScheduledTaskAction -Execute "cmd.exe" `
  -Argument '/c C:\ftpfast\ftpfastsrv.exe --config C:\ftpfast\ftpfastsrv.yaml >> C:\ftpfast\logs\ftpfastsrv.log 2>&1'
$trigger = New-ScheduledTaskTrigger -AtStartup
$princ   = New-ScheduledTaskPrincipal -UserId "SYSTEM" -LogonType ServiceAccount -RunLevel Highest
$set     = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 5 `
  -RestartInterval (New-TimeSpan -Minutes 1) -StartWhenAvailable
Register-ScheduledTask -TaskName ftpfastsrv -Action $action -Trigger $trigger -Principal $princ -Settings $set
Start-ScheduledTask -TaskName ftpfastsrv
```

Manage it:

```powershell
Get-ScheduledTask ftpfastsrv | Get-ScheduledTaskInfo
Stop-ScheduledTask ftpfastsrv; Start-ScheduledTask ftpfastsrv     # apply config changes
Get-Content C:\ftpfast\logs\ftpfastsrv.log -Wait -Tail 50
Invoke-WebRequest http://127.0.0.1:9121/healthz -UseBasicParsing
```

Windows has no `SIGHUP`, so restart the task to reload users, TLS certificates and limits. Stopping the task ends the process immediately instead of draining, so stop it when no transfers are running. If you need a true Windows service, wrap the same command line with a service manager such as NSSM.

### 7. Test from a client

From any machine with `ftpfast`, using the options from [Client usage](#client-usage):

```sh
ftpfast --host files.example.com --user media-ingest --password-file ~/.pw --insecure put ./test.bin /test.bin
```

Drop `--insecure` once the server uses a certificate your client trusts.

---

## Server setup (macOS)

macOS has no systemd, no `useradd`, and no `/var/lib`, so the server runs as your own user under `launchd` with everything under your home directory. The config format and options are the same as in the Linux section above.

### 1. Install the binaries and create directories

```sh
curl -fsSL https://raw.githubusercontent.com/dlevinson5/ftpfast/main/install.sh | sh -s -- --server

mkdir -p ~/.config/ftpfast/tls ~/.local/share/ftpfast/data ~/.local/share/ftpfast/manifests ~/Library/Logs
chmod 700 ~/.config/ftpfast
```

### 2. Create a TLS certificate

macOS ships LibreSSL as `openssl`, so use RSA keys for a self-signed test certificate (use a real certificate in production):

```sh
openssl req -x509 -newkey rsa:2048 -nodes -days 365 \
  -subj "/CN=$(hostname)" \
  -keyout ~/.config/ftpfast/tls/server.key -out ~/.config/ftpfast/tls/server.crt
chmod 600 ~/.config/ftpfast/tls/server.key
```

Clients that don't trust a self-signed certificate need `--insecure` (or `insecure_skip_verify: true`).

### 3. Create the config

```sh
cp cfg/ftpfastsrv.yaml ~/.config/ftpfast/ftpfastsrv.yaml      # from a clone of this repo
printf 'Password for the FTP user: '; stty -echo; read -r pw; stty echo; echo
printf '%s' "$pw" | ftpfastsrv --hash-password; unset pw    # paste the output into password_hash
```

Then edit `~/.config/ftpfast/ftpfastsrv.yaml`. `~` is expanded in these paths:

```yaml
server:
  listen_addr: "0.0.0.0:2121"
  tls:
    cert_file: "~/.config/ftpfast/tls/server.crt"
    key_file: "~/.config/ftpfast/tls/server.key"
storage:
  root_dir: "~/.local/share/ftpfast/data"
multipart:
  state_dir: "~/.local/share/ftpfast/manifests"
```

Put the real hash in `users[].password_hash`. Keep `storage.root_dir` and `multipart.state_dir` on the same APFS volume when you can, because the final commit is an atomic rename.

### 4. Run it

In the foreground, to check the config:

```sh
ftpfastsrv --config ~/.config/ftpfast/ftpfastsrv.yaml
```

As a background service with `launchd` (plist in [deploy/launchd/com.ftpfast.ftpfastsrv.plist](deploy/launchd/com.ftpfast.ftpfastsrv.plist)):

```sh
sed "s#__HOME__#$HOME#g" deploy/launchd/com.ftpfast.ftpfastsrv.plist > ~/Library/LaunchAgents/com.ftpfast.ftpfastsrv.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.ftpfast.ftpfastsrv.plist

launchctl kill HUP gui/$(id -u)/com.ftpfast.ftpfastsrv       # reload config without dropping transfers
launchctl kickstart -k gui/$(id -u)/com.ftpfast.ftpfastsrv   # restart
launchctl bootout gui/$(id -u)/com.ftpfast.ftpfastsrv        # stop and unload
tail -f ~/Library/Logs/ftpfastsrv.log
```

A launch agent starts when you log in and stops when you log out. For a headless Mac that should serve files without a login session, install the plist in `/Library/LaunchDaemons` instead, run `launchctl bootstrap system ...`, and add a `UserName` key so it doesn't run as root.

### 5. macOS notes

- **Firewall:** the first time `ftpfastsrv` listens, macOS may ask whether to allow incoming connections. Allow it, or add `/usr/local/bin/ftpfastsrv` under System Settings > Network > Firewall. Make sure port `2121` and the passive range `50000-50499` are reachable.
- **Sleep:** a sleeping Mac drops connections. For a server, run `sudo pmset -a sleep 0` or use `caffeinate -s ftpfastsrv ...`.
- **Disk access:** if `storage.root_dir` is under `~/Documents`, `~/Desktop` or an external drive, macOS may block access until you grant the terminal (or `ftpfastsrv`) Full Disk Access. The default path under `~/.local/share` avoids this.
- **Health check:** `curl -s http://127.0.0.1:9121/healthz` works the same as on Linux.

---

## Client usage

The client is configured entirely by command-line options (there is no client config file). Every option has a default, so only specify what differs.

| Option | Default | Meaning |
|--------|---------|---------|
| `--host HOST` | `127.0.0.1` | server host (or give `host [port]` as ftp(1) does, or use a URL) |
| `--port N` | `2121` | server port |
| `--user NAME` | none | username |
| `--password PW` | none | password (visible in the process list; prefer the next two) |
| `--password-file FILE` | none | read the password from a file |
| `FTPFAST_PASSWORD` (env) | none | password from the environment |
| `--tls` / `--no-tls` | TLS on | explicit FTPS on or off |
| `--tls-min-version V` | `1.2` | `1.2` or `1.3` |
| `--insecure` | off | skip certificate verification (self-signed certs) |
| `--part-size-mib N` | `16` | multipart part size, 5..5120 |
| `--concurrency N` | `16` | upload and download workers |
| `--upload-concurrency N` / `--download-concurrency N` | `16` | per-direction workers |
| `--no-multipart` | off | plain single-stream FTP |
| `--no-xmp` | off | don't use the multipart extensions for uploads |
| `--no-progress` | off | hide the progress bar |
| `--state-dir DIR` | `$TMPDIR/ftpfast-<uid>` | resume manifests and database |
| `--profile NAME` | `default` | resume-state profile name |

```sh
ftpfast --host files.example.com --port 2121 --user media-ingest --password-file ~/.pw \
  put ./master.mov /ingest/master.mov
ftpfast --user media-ingest --password-file ~/.pw ls ftp://files.example.com/ingest
```

### Keeping the password off the command line

Create a password file once and pass it with `--password-file` (works in zsh and bash). A shell alias avoids retyping the other options:

```sh
mkdir -p ~/.config/ftpfast && chmod 700 ~/.config/ftpfast
printf 'FTP password: '; stty -echo; read -r pw; stty echo; echo
printf '%s' "$pw" > ~/.config/ftpfast/password; unset pw
chmod 600 ~/.config/ftpfast/password

alias ff='ftpfast --host files.example.com --user media-ingest --password-file ~/.config/ftpfast/password'
```

Then:

```sh
ff put  ./master.mov /ingest/master.mov    # parallel multipart upload
ff get  /ingest/master.mov ./copy.mov      # parallel range download
ff resume                                  # resume interrupted transfer(s)
ff status /ingest/master.mov               # server-side part status + local manifests
ff abort  /ingest/master.mov               # abort upload, purge server + local state
ff ls     /ingest
ff mkdir  -p /ingest/2026/12
ff rm     /ingest/old.mov
ff rm     -d /ingest/2026/12               # remove empty directory
```

### cp / mv / ls / rm with `ftp://` URLs

`cp` and `mv` take a local path or an `ftp://` URL on either side. `ls` and `rm` accept a URL
too (a plain path still means the configured server). Options such as `--user` are not needed when the URL
carries the credentials.

```sh
ftpfast cp ./master.mov ftp://user:pass@host/ingest/master.mov   # upload (multipart)
ftpfast cp ftp://user:pass@host/ingest/master.mov ./copy.mov     # download
ftpfast cp ./master.mov ftp://user:pass@host/ingest/             # trailing / keeps the file name
ftpfast cp ftp://u:p@hostA/a.mov ftp://u:p@hostB/a.mov           # server to server, staged via a temp file
ftpfast mv ftp://user:pass@host/ingest/a.mov ftp://user:pass@host/archive/a.mov   # server-side rename
ftpfast mv ./master.mov ftp://user:pass@host/ingest/             # upload, then delete the local file
ftpfast ls ftp://user:pass@host/ingest
ftpfast rm ftp://user:pass@host/ingest/old.mov
```

URL form: `ftp://[user[:password]@]host[:port]/path`. A missing user or password falls back to the
config. A missing port uses `--port` (default 2121) for the `--host` server, otherwise 21. TLS follows
`--tls`/`--no-tls` (default on); `ftps://` forces it. Percent-encode special characters in the password
(`@` is `%40`). A password in a URL is visible in shell history and the process list, so
prefer `--password-file` or `FTPFAST_PASSWORD` for anything sensitive. `mv` across servers
deletes the source only after the copy succeeded. `--no-multipart` applies to all of these.

### Interactive shell

Run `ftpfast` with no subcommand (or `ftpfast shell`, or `ftpfast [host [port]]`) for an `ftp(1)`-style prompt. `ftpfast --show-config` (with any other options) prints the effective settings without connecting (the password itself is never shown).

```text
$ ftpfast
Connected to files.example.com.
230 User media-ingest logged in.
ftpfast> cd ingest
ftpfast> put master.mov
ftpfast> mget *.txt
ftpfast> quit
```

It behaves like a normal FTP client (`ls`, `dir`, `nlist`, `pwd`, `cd`, `cdup`, `lcd`, `get`, `put`, `mget`, `mput`, `mdelete`, `delete`, `mkdir`, `rmdir`, `rename`, `size`, `prompt`, `status`, `help`, `!cmd`, `quit`), except `get`/`put`/`mget`/`mput` use parallel multipart transfers when the server supports them and fall back to plain single-stream FTP otherwise. `mpstatus`, `resume`, and `abort` expose the multipart extras. Ctrl-C interrupts the running transfer without leaving the shell. Transfers are always binary.

`--no-multipart` forces plain single-stream FTP (`STOR`/`RETR`) in both directions, even against an `ftpfastsrv` server. In the interactive shell, `multipart off` / `multipart on` switches at runtime and `multipart` shows the current mode. Without it, uploads also use plain `STOR` automatically if the server doesn't advertise `X-MP` or `use_xmp_extensions` is `false`.

Every option is optional. Unspecified options use built-in defaults (`127.0.0.1:2121`, explicit FTPS, 16 MiB parts, 16 workers) and keeps resume manifests and the resume database in a per-user temp directory (`$TMPDIR/ftpfast-<uid>/manifests` and `resume.db`). Pass `--state-dir DIR` to keep them somewhere durable, since the OS may clear the temp directory.

**Exit codes:**

| Code | Meaning |
|------|---------|
| `0` | Success |
| `1` | Config, usage, TLS, or authentication error |
| `2` | Network, protocol, checksum, or storage error |
| `3` | Aborted (`Ctrl-C` / `SIGTERM`, or an aborted upload) |

---

## `X-MP` protocol reference

When `multipart_advertise: true`, `FEAT` includes `X-MP INIT;PART;COMPLETE;STATUS;ABORT`. Paths are always the **last** argument, so file names containing spaces work.

| Command | Reply |
|---------|-------|
| `SITE MPINIT <part_size> <total_size> <path>` | `200 MPINIT upload_id=<id> part_size=<n> total_size=<n>`. Idempotent when the sizes match. |
| `SITE MPPART <upload_id> <part_no> <size> <sha256>` | `200`. Arms the next `STOR` on this session to receive that part. `STOR` then returns `226`, or `550` on a size or digest mismatch. |
| `SITE MPCOMPLETE <upload_id>` | `200 MPCOMPLETE ... size=<n> sha256=<hex>`, or `550 Incomplete parts`. |
| `SITE MPSTATUS <path>` | `200 MPSTATUS {json}` with `upload_id`, `part_size`, `completed_parts`, and `contiguous_offset`, or `450`. |
| `SITE MPABORT <path>` | `200 MPABORT aborted upload_id=<id>`, or `450`. |

---

## Client SDKs

Libraries for using the multipart verbs (`MPINIT`, `MPPART`, `MPCOMPLETE`, `MPSTATUS`, `MPABORT`) from your own programs live in [clients/](clients/README.md). All three expose the same `FTPFast` controller and `FTPFastConfig`, defined by the [Client API Specification](docs/CLIENT_API_SPEC.md):

| SDK | Folder |
|-----|--------|
| Go | [clients/golang](clients/golang) |
| Node.js (TypeScript) | [clients/nodejs](clients/nodejs) |
| .NET (C#) | [clients/.net](clients/.net) |

The [examples/](examples/README.md) folder has one program per language that uploads a 500 MB file with and without multipart and compares the times.

---

## Repository layout

```text
cmd/ftpfastsrv/          server daemon
cmd/ftpfast/           CLI client
src/config/       YAML parser + client/server config
src/auth/         Argon2id / BLAKE2b password hashing
src/ratelimit/    per-stream token-bucket limiter
src/ftp/          FTP/FTPS server + client, PASV/EPSV, X-MP
src/multipart/    staging engine, range downloader, orphan sweeper, client coordinator
src/manifest/     manifests, SHA-256 helpers, resume.db
src/telemetry/    JSON logging, /healthz, /metrics
deploy/                systemd unit, launchd plist, sample server config
cfg/                   sample ftpfastsrv.yaml
docs/SPEC.md           specification
docs/CLIENT_API_SPEC.md  client SDK API specification
clients/               client SDKs: golang/, nodejs/ (TypeScript), .net/ (C#)
examples/              upload-comparison examples for each SDK
install.sh             curl installer
```
