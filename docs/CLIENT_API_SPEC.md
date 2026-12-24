# ftpfast Client SDK API Specification (v1.0)

**Applies to:** `clients/golang`, `clients/nodejs` (TypeScript), `clients/.net` (C#)
**Server dependency:** `ftpfastsrv` (see [SPEC.md](SPEC.md) and the `X-MP` protocol reference in the [README](../README.md)).

Every client SDK exposes **one controller type named `FTPFast`** that is constructed from **one configuration
type named `FTPFastConfig`**. The operations, their semantics, the defaults, the result shapes and the error
categories are identical in every language. Only the *spelling* follows each language's idioms
(see [§2 Naming rules](#2-naming-rules)). A program written against one SDK can be ported to another by
changing syntax only.

---

## 1. Goals and non-goals

* Expose all standard FTP/FTPS operations as methods on `FTPFast`.
* Expose the multipart delivery extension (`SITE MPINIT`, `MPPART`, `MPCOMPLETE`, `MPSTATUS`, `MPABORT`) as
  first-class operations. `upload` and `download` use it automatically when the server supports it.
* Accept every setting that the command-line client (`ftpfast`) accepts for transfers and connection handling.
* Fall back transparently to single-stream `STOR` / `RETR` against ordinary FTP servers.
* Pure standard library implementations: no third-party runtime dependencies in Go, C# (BCL only) or Node.js
  (built-in `net`, `tls`, `fs`, `crypto`).

Non-goals: SFTP, implicit FTPS (port 990), active mode (`PORT`), proxy support, a local resume database.
Resume is driven by the server's `SITE MPSTATUS` (see [§6.4](#64-resumeupload)).

---

## 2. Naming rules

The canonical names in this document are written in `camelCase`. Each SDK maps them mechanically:

| Concept | Canonical | Go | TypeScript (Node.js) | C# (.NET) |
|---------|-----------|----|----------------------|-----------|
| Controller type | `FTPFast` | `ftpfast.FTPFast` | `FTPFast` | `FTPFast` |
| Config type | `FTPFastConfig` | `ftpfast.FTPFastConfig` | `FTPFastConfig` | `FTPFastConfig` |
| Method | `uploadFile` | `UploadFile` | `uploadFile` | `UploadFileAsync` |
| Config field | `partSizeMiB` | `PartSizeMiB` | `partSizeMiB` | `PartSizeMiB` |
| Result field | `bytesTransferred` | `BytesTransferred` | `bytesTransferred` | `BytesTransferred` |
| Error category | `AuthenticationError` | `ErrAuthentication` | `AuthenticationError` | `FTPFastAuthenticationException` |

Go packages already provide a namespace, but the Go types are deliberately *not* renamed to avoid the stutter
(`ftpfast.FTPFast`, `ftpfast.FTPFastConfig`): this keeps the two canonical names greppable across languages.

Rules:

1. **Go**: exported `PascalCase`; the first parameter of every I/O method is `context.Context`; every
   fallible method returns `error` as its last result.
2. **TypeScript**: `camelCase`; every I/O method returns a `Promise`; cancellation uses `AbortSignal`.
3. **C#**: `PascalCase`; every I/O method is `async`, returns `Task`/`Task<T>` and carries the suffix `Async`;
   cancellation uses `CancellationToken`.
4. Byte counts are 64-bit integers (`int64`, `number` (safe up to 2^53), `long`).
5. Durations are expressed in **milliseconds** in config fields (`timeoutMs`) and in result fields
   (`durationMs`), in every language.
6. Remote paths are always POSIX-style strings using `/`.

---

## 3. `FTPFastConfig`

All fields are optional. Unspecified fields take the default shown. Every field corresponds to a command-line
option of `ftpfast`.

| Field | Type | Default | CLI equivalent | Meaning |
|-------|------|---------|----------------|---------|
| `host` | string | `"127.0.0.1"` | `--host` | Server host name or IP address. |
| `port` | int | `2121` | `--port` | Control-connection port (1..65535). |
| `username` | string | `""` | `--user` | Login name. |
| `password` | string | `""` | `--password` | Password. If empty and `passwordFile` is set, it is read from the file. If still empty, the environment variable `FTPFAST_PASSWORD` is used. |
| `passwordFile` | string | `""` | `--password-file` | Path of a file holding the password (trailing newline trimmed). |
| `tls` | bool | `true` | `--tls` / `--no-tls` | Use explicit FTPS (`AUTH TLS`, `PBSZ 0`, `PROT P`). |
| `tlsMinVersion` | string | `"1.2"` | `--tls-min-version` | `"1.2"` or `"1.3"`. Any other value is a `ConfigError`. |
| `insecureSkipVerify` | bool | `false` | `--insecure` | Skip TLS certificate verification (self-signed test servers). |
| `partSizeMiB` | int | `16` | `--part-size-mib` | Multipart part size in MiB. Clamped to `5..5120`. |
| `uploadConcurrency` | int | `16` | `--upload-concurrency` / `--concurrency` | Parallel part uploads (>= 1). |
| `downloadConcurrency` | int | `16` | `--download-concurrency` / `--concurrency` | Parallel range downloads (>= 1). |
| `disableMultipart` | bool | `false` | `--no-multipart` | Force plain single-stream `STOR` / `RETR` for uploads and downloads. |
| `useXmpExtensions` | bool | `true` | `--no-xmp` (inverted) | When `false`, uploads do not use the `X-MP` verbs even if advertised. |
| `timeoutMs` | int | `30000` | (internal) | Connect, TLS-handshake and per-command reply timeout. `0` selects the default. |
| `onProgress` | callback | none | progress bar | `(done, total)`, invoked as bytes complete. Per-call callbacks override it (see [§5](#5-transferoptions)). |

CLI options that have **no** SDK field: `--no-progress` (omit `onProgress`), `--state-dir` and `--profile`
(the SDKs keep no local resume database), `--show-config` (use the `describe`/`toString` helper if needed).

### 3.1 Validation and normalisation

`FTPFast` validates the config in its constructor / `New` function and throws / returns a `ConfigError` for:
`port` outside `1..65535`, an unknown `tlsMinVersion`, or an unreadable `passwordFile`.
It silently normalises: `partSizeMiB` into `5..5120` (a value `<= 0` becomes `16`),
`uploadConcurrency` / `downloadConcurrency` `<= 0` become `16`, `timeoutMs <= 0` becomes `30000`.

`FTPFastConfig` is copied when the controller is constructed; later changes to the original object have no effect.

### 3.2 Obtaining the defaults

TypeScript (optional properties) and C# (property initialisers) apply the defaults of the table above
automatically. Go cannot tell an unset `bool` from `false`, so the Go SDK provides `DefaultConfig()` (returning an
`FTPFastConfig` populated with the defaults above); callers start from it and override fields. For parity, every SDK
exposes a `defaultConfig()` helper (`DefaultConfig()` in Go, `FTPFastConfig.Default()` in C#, `defaultConfig()` in
TypeScript). Numeric and string fields left at their zero value are normalised to their defaults in every language.

---

## 4. `FTPFast` controller

### 4.1 Lifecycle

`FTPFast` owns one **control session** (used for all standard FTP commands) and opens additional, short-lived
or pooled sessions as workers for parallel part transfers. All sessions authenticate with the same config.

* The control session is opened **lazily** on first use, or explicitly with `connect`.
* The controller is **not** safe for concurrent use of the *control-session* operations (`list`, `cwd`, ...).
  Transfers (`upload`, `download`, `resumeUpload`) open their own sessions and may run concurrently with each
  other. Implementations serialise control-session commands internally; they must never interleave two commands.
* `close` sends `QUIT` (best effort) and releases the control session. It is idempotent. After `close`,
  the controller may be reused (it reconnects lazily).
* C# implements `IAsyncDisposable`/`IDisposable`; Go callers `defer ff.Close()`; TypeScript callers
  `await ff.close()`.

### 4.2 Method summary

Canonical names, parameters and results. Language mappings follow [§2](#2-naming-rules).

#### Connection

| Method | Parameters | Result | Description |
|--------|------------|--------|-------------|
| `connect` | – | – | Opens and authenticates the control session (TLS upgrade, `USER`/`PASS`, `TYPE I`, `FEAT`). |
| `close` | – | – | `QUIT` and disconnect. |
| `isConnected` | – | bool | `true` if a control session is open. |
| `features` | – | map string→string | The parsed `FEAT` response (upper-cased feature name → arguments). Connects if needed. |
| `supportsMultipart` | – | bool | `true` if the server advertised `X-MP`. Connects if needed. |
| `noop` | – | – | `NOOP`; verifies the control connection / keeps it alive. |

#### Standard FTP operations

| Method | Parameters | Result | FTP verbs |
|--------|------------|--------|-----------|
| `pwd` | – | string | `PWD` |
| `cwd` | `path` | – | `CWD` |
| `cdup` | – | – | `CDUP` |
| `list` | `path = ""` | `FileEntry[]` | `EPSV`/`PASV` + `LIST` |
| `listNames` | `path = ""` | string[] | `EPSV`/`PASV` + `NLST` |
| `mkdir` | `path` | – | `MKD` |
| `mkdirAll` | `path` | – | repeated `MKD`; existing directories are tolerated |
| `rmdir` | `path` | – | `RMD` |
| `delete` | `path` | – | `DELE` |
| `rename` | `from`, `to` | – | `RNFR` + `RNTO` |
| `size` | `path` | int64 | `SIZE` |
| `modifiedTime` | `path` | timestamp (UTC) | `MDTM` |
| `exists` | `path` | bool | `SIZE`, then `CWD` round-trip for directories |

`delete` is spelled `Delete` (Go), `delete` (TypeScript, as a method name this is legal) and `DeleteAsync` (C#).

#### Transfers

| Method | Parameters | Result | Description |
|--------|------------|--------|-------------|
| `uploadFile` | `localPath`, `remotePath`, `options?` | `TransferResult` | Uploads a local file. Multipart when allowed, otherwise `STOR`. |
| `downloadFile` | `remotePath`, `localPath`, `options?` | `TransferResult` | Downloads to a local file. Parallel `REST`+`RETR` ranges when allowed, otherwise `RETR`. |
| `uploadBytes` | `data`, `remotePath`, `options?` | `TransferResult` | Uploads an in-memory buffer (`[]byte`, `Buffer`/`Uint8Array`, `byte[]`). Same multipart rules. |
| `downloadBytes` | `remotePath`, `options?` | `{ data, result }` | Downloads into memory. Single stream; intended for small files. |

#### Multipart (X-MP) operations

| Method | Parameters | Result | FTP verbs |
|--------|------------|--------|-----------|
| `multipartStatus` | `remotePath` | `MultipartStatus` or none | `SITE MPSTATUS` |
| `multipartAbort` | `remotePath` | string (aborted upload id) | `SITE MPABORT` |
| `resumeUpload` | `localPath`, `remotePath`, `options?` | `TransferResult` | `MPSTATUS` + missing `MPPART`s + `MPCOMPLETE` |

"none" means: Go returns `nil, nil`, TypeScript returns `null`, C# returns `null`.

---

## 5. `TransferOptions`

Optional per-call overrides. All fields optional.

| Field | Type | Meaning |
|-------|------|---------|
| `multipart` | bool or unset | `false` forces single-stream for this call; unset (default) follows the controller config; `true` is the same as unset (multipart can never be forced against a server that does not support it). |
| `onProgress` | `(done, total)` callback | Overrides `FTPFastConfig.onProgress` for this call. Called with cumulative bytes done and total bytes (`total` is `-1`/unknown only for downloads from servers without `SIZE`). Calls may come from several workers, but are serialised and `done` is monotonically non-decreasing. |
| cancellation | context / `signal` / `CancellationToken` | Go: the `context.Context` argument; TypeScript: `options.signal` (`AbortSignal`); C#: the `CancellationToken` argument. |

In Go and C# every I/O method (including the control operations) is cancellable. In TypeScript only the transfer
methods accept `options.signal`; control operations (`list`, `mkdir`, ...) are bounded by `timeoutMs` instead.

---

## 6. Behavioural contract

### 6.1 `uploadFile` / `uploadBytes`

1. Resolve effective mode: multipart is used only if **all** hold: `disableMultipart == false`,
   `options.multipart != false`, `useXmpExtensions == true`, the server advertises `X-MP` in `FEAT`.
2. **Single-stream mode:** `EPSV`/`PASV` + `STOR <remotePath>` on that same dedicated session; `mode = "stream"`, `parts = 1`.
3. **Multipart mode:**
   1. `SITE MPINIT <partSize> <totalSize> <remotePath>` on a dedicated session (never the shared control
      session); parse `upload_id` and the server-adjusted `part_size` from the `200` reply. Then close that session
      (it would otherwise idle).
   2. Plan parts: `ceil(totalSize / partSize)` parts, 1-indexed, all `partSize` bytes except the last.
   3. Start `min(uploadConcurrency, parts)` workers. Each worker owns **one dedicated session** (opened lazily
      and reused for its parts). For each part: compute the lowercase-hex SHA-256 of the part bytes,
      send `SITE MPPART <upload_id> <n> <size> <sha256>` (expect `200`), then `STOR <remotePath>` carrying exactly
      that part's bytes (expect `226`/`250`).
   4. Retry each part up to **3 attempts** with exponential backoff (150 ms base, doubling, plus up to 100 ms
      jitter), discarding the failed session between attempts. Authentication and TLS failures are not retried.
   5. After all parts succeed: open a session and send `SITE MPCOMPLETE <upload_id>` (no reply timeout),
      expecting `200`. Retry up to 3 times, except for `550`.
   6. A zero-byte file is uploaded with `MPINIT` + `MPCOMPLETE` and no parts.
4. On any failure (other than cancellation) the first error is returned and remaining workers are cancelled.
   The server-side upload is **left in place** so `resumeUpload` can continue it; call `multipartAbort` to discard it.
5. Returns a `TransferResult` ([§7](#7-result-types)).

### 6.2 `downloadFile` / `downloadBytes`

1. If `disableMultipart` or `options.multipart == false`: single `RETR` stream.
2. Otherwise `SIZE` the file. If `SIZE` fails with `550` the error is `NotFoundError`; with any other failure fall
   back to a single `RETR` stream.
3. If the server advertises `REST STREAM`, the file is larger than one part, and `downloadConcurrency > 1`:
   split into `partSize` ranges, and have workers run `REST <offset>` + `RETR` per range, writing each range at its
   offset in `<localPath>.ftpfast.part`. The last range is read to EOF so the server finishes with a clean `226`;
   interior ranges stop reading after `length` bytes (a `426`/`451` reply to that early close is expected and ignored).
   Ranges retry like upload parts.
4. The part file is renamed to `localPath` only when complete and its size equals the `SIZE` value. A failed
   single-stream download deletes the part file.
5. `mode` is `"range"` for parallel downloads, `"stream"` otherwise.

`downloadFile` creates missing parent directories of `localPath`.

### 6.3 Control operations

All standard operations send the verbs listed in the table in [§4.2](#42-method-summary) on the control session,
expect the success code listed in [§9](#9-reply-codes), and map any other code to a `ReplyError` (or a more specific
category, [§8](#8-errors)). Data-connection commands (`list`, `listNames`, transfers) always open a fresh passive
data connection with `EPSV` (falling back to `PASV`), always **connect to the control host** (ignoring the address
in the reply, which is NAT-safe), and, when `tls` is enabled, wrap it in TLS (`PROT P`) reusing the control
connection's TLS session where the platform allows it.

`mkdirAll` splits the path, creates every segment and treats "already exists" (any `550`) on the final segment as
success if `CWD` to it works.

`exists` returns `true` if `SIZE` succeeds or `CWD` into the path succeeds (the working directory is restored).

### 6.4 `resumeUpload`

Resumes an interrupted multipart upload of `localPath` to `remotePath`:

1. If multipart is unavailable (disabled by config/options or no `X-MP`): if the server supports `REST STREAM` and
   reports a smaller `SIZE` for `remotePath` than the local file, continue with `REST <size>` + `STOR` of the remaining
   bytes; otherwise upload from the start.
2. `SITE MPSTATUS <remotePath>`. If there is no active upload (`450`), or its `part_size` or `total_size` differs
   from the local file, start a fresh multipart upload as in [§6.1](#61-uploadfile--uploadbytes).
3. Otherwise hash each local part and compare with the digest the server reports for it. Parts with matching
   digests are skipped (counted in progress); all others are uploaded, then `MPCOMPLETE` is sent.

### 6.5 `multipartStatus` / `multipartAbort`

* `multipartStatus` returns `MultipartStatus` or none when the server replies `450`. Returns none (without error)
  if the server does not advertise `X-MP`.
* `multipartAbort` returns the aborted upload id. If the server replies `450` it fails with `NoUploadError`.
  It fails with `UnsupportedError` if the server does not advertise `X-MP`.

### 6.6 Progress

`onProgress(done, total)` is called after each completed part (multipart) or continuously (single-stream), and
once with `(total, total)` when a transfer finishes. It must never be invoked after the transfer method has returned.

---

## 7. Result types

### 7.1 `FileEntry`

| Field | Type | Meaning |
|-------|------|---------|
| `name` | string | File or directory name (may contain spaces). |
| `size` | int64 | Size in bytes (`0` for directories if unreported). |
| `isDirectory` | bool | `true` for directories. |
| `isSymlink` | bool | `true` for symbolic links (`l` in the type column). |
| `modifiedTime` | timestamp (UTC) or none | Parsed from the listing (`Jan _2 15:04` or `Jan _2  2006`); none if unparseable. |
| `permissions` | string | The 10-character mode string, e.g. `-rw-r--r--`. |
| `raw` | string | The unparsed `LIST` line. |

Listing lines that cannot be parsed are returned with `name = raw`, `size = 0`, and the other fields at their zero value.

### 7.2 `TransferResult`

| Field | Type | Meaning |
|-------|------|---------|
| `direction` | string | `"upload"` or `"download"`. |
| `localPath` | string | Local path (empty for `uploadBytes`/`downloadBytes`). |
| `remotePath` | string | Remote path. |
| `uploadId` | string | The server's multipart upload id (empty unless `mode == "multipart"`). |
| `bytesTransferred` | int64 | Total bytes moved. |
| `parts` | int | Number of parts or ranges (`1` for streams). |
| `mode` | string | `"multipart"`, `"range"` or `"stream"`. |
| `durationMs` | int64 | Wall-clock duration, in milliseconds. |
| `throughputMBps` | float64 | `bytesTransferred / 1,000,000 / seconds` (decimal megabytes per second). `0` if the duration was zero. |

### 7.3 `MultipartStatus`

| Field | Type | JSON key |
|-------|------|----------|
| `uploadId` | string | `upload_id` |
| `remotePath` | string | `remote_path` |
| `totalSize` | int64 | `total_size` |
| `partSize` | int64 | `part_size` |
| `completedParts` | int[] | `completed_parts` |
| `contiguousOffset` | int64 | `contiguous_offset` |
| `parts` | `PartInfo[]` | `parts` |

`PartInfo`: `partNumber` (`part_number`), `offset`, `size`, `digest` (`sha256:<hex>`), `uploaded` (bool).

---

## 8. Errors

All errors derive from one base type so callers can catch broadly or narrowly.

| Category | Go | TypeScript / C# class | When |
|----------|----|-----------------------|------|
| Base | `ErrFTPFast` (every error below matches it via `errors.Is`) | `FTPFastError` / `FTPFastException` | Anything below. |
| Config | `ErrConfig` | `ConfigError` / `FTPFastConfigException` | Invalid `FTPFastConfig`. |
| Authentication | `ErrAuthentication` | `AuthenticationError` / `FTPFastAuthenticationException` | `USER`/`PASS` rejected. |
| TLS | `ErrTLS` | `TlsError` / `FTPFastTlsException` | `AUTH TLS` rejected or handshake/verification failed. |
| Reply | `*ReplyError` | `ReplyError` / `FTPFastReplyException` | Unexpected FTP reply; carries `code` (int) and `message`. |
| Not found | `ErrNotFound` | `NotFoundError` / `FTPFastNotFoundException` | A `550` reply (a subtype of `ReplyError`). |
| No upload | `ErrNoUpload` | `NoUploadError` / `FTPFastNoUploadException` | `MPABORT` found nothing to abort (`450`). |
| Unsupported | `ErrUnsupported` | `UnsupportedError` / `FTPFastUnsupportedException` | A multipart-only operation against a server without `X-MP`. |
| Aborted | `ErrAborted` | `AbortedError` / `OperationCanceledException`† | The caller cancelled (context / `AbortSignal` / `CancellationToken`). |

† C# surfaces cancellation as the standard `OperationCanceledException`, as .NET callers expect.

Go: `errors.Is(err, ftpfast.ErrNotFound)`, `errors.As(err, &replyErr)`. TypeScript: `err instanceof NotFoundError`.
C#: `catch (FTPFastNotFoundException)`.

---

## 9. Reply codes

| Operation | Expected | Notes |
|-----------|----------|-------|
| greeting | `220` | |
| `AUTH TLS` | `234` | otherwise `TlsError` |
| `PBSZ 0`, `PROT P`, `TYPE I` | `200` | |
| `USER` | `331` or `230` | |
| `PASS` | `230` | otherwise `AuthenticationError` |
| `FEAT` | `211` | multi-line (`211-` ... `211 End`); feature lines begin with a space |
| `PWD` / `MKD` | `257` | `PWD` path is inside double quotes |
| `CWD`, `CDUP`, `DELE`, `RMD`, `RNTO` | `250` | |
| `RNFR`, `REST` | `350` | |
| `SIZE`, `MDTM` | `213` | |
| `EPSV` | `229` | port parsed from `(|||port|)`; else `PASV` `227` |
| `LIST`, `NLST`, `STOR`, `RETR` | `150`/`125`, then `226`/`250` after data close | |
| `SITE MPINIT`, `MPPART`, `MPCOMPLETE`, `MPSTATUS`, `MPABORT` | `200` | `MPSTATUS`/`MPABORT`: `450` = no active upload |
| `NOOP` | `200` | |

---

## 10. Wire-protocol details every implementation must get right

* Every command ends in `\r\n`. A command containing `CR` or `LF` is rejected locally (`FTPFastError`).
* Replies are multi-line when the 4th character of the first line is `-`; the reply ends at the first line that
  begins with the same three digits followed by a space.
* After `AUTH TLS` returns `234` the **same TCP connection** is upgraded to TLS (`ServerName` = `host`,
  minimum version = `tlsMinVersion`) and all further control traffic is encrypted.
* `LIST`/`NLST` text uses `\r\n` or `\n` line endings; blank lines are ignored.
* `SITE MPINIT` / `STOR` / `RETR` arguments end with the path, so paths with spaces are sent verbatim.
* The data connection is closed by the sender at end of transfer: uploads must flush and close (TLS close-notify
  included) **before** reading the final `226`.
* A part must be hashed over exactly the bytes sent, and the byte count must equal the `size` announced in `MPPART`.
* The transfer type is always binary (`TYPE I`).

---

## 11. Examples (canonical pseudo-code)

```text
cfg = FTPFastConfig{ host: "files.example.com", port: 2121, username: "alice", password: "…" }
ff  = FTPFast(cfg)
ff.connect()
ff.mkdirAll("/ingest/2026")
r = ff.uploadFile("./master.mov", "/ingest/2026/master.mov", { onProgress: print })
print(r.mode, r.parts, r.durationMs, r.throughputMBps)
for e in ff.list("/ingest/2026"): print(e.name, e.size)
ff.downloadFile("/ingest/2026/master.mov", "./copy.mov")
ff.close()
```

Runnable versions live in [`examples/`](../examples/) and upload a 500 MB file twice (multipart and
single-stream) to compare the elapsed time. Per-SDK usage guides: [`clients/`](../clients/README.md).

---

## 12. Conformance checklist for SDK authors

- [ ] `FTPFast` + `FTPFastConfig` with every field of [§3](#3-ftpfastconfig) and identical defaults.
- [ ] Every method of [§4.2](#42-method-summary), with doc comments (GoDoc / TSDoc / XML docs).
- [ ] Error categories of [§8](#8-errors).
- [ ] Multipart upload/resume and range download behaviour of [§6](#6-behavioural-contract).
- [ ] `TransferResult` fields of [§7.2](#72-transferresult), including `throughputMBps`.
- [ ] Zero third-party runtime dependencies.
- [ ] Integration test against `ftpfastsrv` covering: upload (multipart + stream), download (range + stream),
      `list`/`mkdir`/`rename`/`delete`, `multipartStatus`/`multipartAbort`, wrong-password failure.
