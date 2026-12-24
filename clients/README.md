# ftpfast client SDKs

Client libraries for [`ftpfast`](../README.md) servers. Each SDK exposes the **same API** (see the
[Client API Specification](../docs/CLIENT_API_SPEC.md)): one `FTPFast` controller, configured with one
`FTPFastConfig`, supporting every standard FTP/FTPS operation plus the multipart delivery verbs
(`SITE MPINIT`, `MPPART`, `MPCOMPLETE`, `MPSTATUS`, `MPABORT`). Uploads and downloads use parallel,
SHA-256 verified parts automatically when the server supports them, and fall back to plain `STOR`/`RETR` against
ordinary FTP servers.

| SDK | Folder | Language | Requires | Dependencies |
|-----|--------|----------|----------|--------------|
| Go | [`golang/`](golang) | Go | Go 1.21+ | standard library only |
| Node.js | [`nodejs/`](nodejs) | TypeScript | Node.js 18+ | none at runtime |
| .NET | [`.net/`](.net) | C# | .NET Standard 2.1 / .NET 6+ | BCL only |

Runnable [examples](../examples) upload a 500 MB file with and without multipart and compare the times.

## Installing from GitHub

The SDKs are published from this repository by the [Publish client SDKs](../.github/workflows/publish-clients.yml)
workflow, which runs when a `vX.Y.Z` release tag is pushed (or manually via *Run workflow*). All three SDKs get the tag's version.

| SDK | Where it lives | Install |
|-----|----------------|---------|
| Go | git tag `clients/golang/vX.Y.Z` (subdirectory modules are versioned by a path-prefixed tag) | `go get github.com/dlevinson5/ftpfast/clients/golang@vX.Y.Z` |
| Node.js | GitHub Packages npm registry, `@dlevinson5/ftpfast` | `npm install @dlevinson5/ftpfast` |
| .NET | GitHub Packages NuGet feed, `FtpFast` | `dotnet add package FtpFast` |

GitHub Packages requires authentication even to download public packages. Create a personal access token (classic)
with the `read:packages` scope, then:

```sh
# Node.js: add to ~/.npmrc or the project's .npmrc
@dlevinson5:registry=https://npm.pkg.github.com
//npm.pkg.github.com/:_authToken=${GITHUB_TOKEN}

# .NET
dotnet nuget add source https://nuget.pkg.github.com/dlevinson5/index.json \
  --name github-ftpfast --username <github-user> --password "$GITHUB_TOKEN" --store-password-in-clear-text

# Go (only needed while the repository is private)
export GOPRIVATE=github.com/dlevinson5/ftpfast
git config --global url."https://<github-user>:${GITHUB_TOKEN}@github.com/".insteadOf "https://github.com/"
```

In GitHub Actions, use the built-in `GITHUB_TOKEN` (the workflow needs `packages: read`).

## The same program in three languages

<table>
<tr><th>Go</th><th>TypeScript</th><th>C#</th></tr>
<tr><td>

```go
cfg := ftpfast.DefaultConfig()
cfg.Host = "files.example.com"
cfg.Username = "alice"
cfg.Password = "secret"
ff, _ := ftpfast.New(cfg)
defer ff.Close()

res, err := ff.UploadFile(ctx,
    "./master.mov", "/ingest/master.mov", nil)
fmt.Println(res.Mode, res.Parts, res.DurationMs)
```

</td><td>

```ts
const ff = new FTPFast({
  host: 'files.example.com',
  username: 'alice',
  password: 'secret',
});
try {
  const res = await ff.uploadFile(
    './master.mov', '/ingest/master.mov');
  console.log(res.mode, res.parts, res.durationMs);
} finally {
  await ff.close();
}
```

</td><td>

```csharp
await using var ff = new FTPFast(new FTPFastConfig {
    Host = "files.example.com",
    Username = "alice",
    Password = "secret",
});
var res = await ff.UploadFileAsync(
    "./master.mov", "/ingest/master.mov");
Console.WriteLine($"{res.Mode} {res.Parts} {res.DurationMs}");
```

</td></tr>
</table>

## Configuration (`FTPFastConfig`)

Every field corresponds to an option of the `ftpfast` command line client and has the same default in all SDKs.

| Field | Default | CLI option |
|-------|---------|------------|
| `host` / `port` | `127.0.0.1` / `2121` | `--host` / `--port` |
| `username` | – | `--user` |
| `password`, `passwordFile` | – (then `FTPFAST_PASSWORD`) | `--password`, `--password-file` |
| `tls`, `tlsMinVersion`, `insecureSkipVerify` | on, `"1.2"`, off | `--tls`/`--no-tls`, `--tls-min-version`, `--insecure` |
| `partSizeMiB` | `16` (5..5120) | `--part-size-mib` |
| `uploadConcurrency`, `downloadConcurrency` | `16`, `16` | `--upload-concurrency`, `--download-concurrency` |
| `disableMultipart`, `useXmpExtensions` | off, on | `--no-multipart`, `--no-xmp` |
| `timeoutMs` | `30000` | – |
| `onProgress` | none | progress bar |

## Operations

| Area | Methods (canonical names) |
|------|---------------------------|
| Connection | `connect`, `close`, `isConnected`, `features`, `supportsMultipart`, `noop` |
| Directories | `pwd`, `cwd`, `cdup`, `list`, `listNames`, `mkdir`, `mkdirAll`, `rmdir`, `exists` |
| Files | `delete`, `rename`, `size`, `modifiedTime` |
| Transfers | `uploadFile`, `downloadFile`, `uploadBytes`, `downloadBytes`, `resumeUpload` |
| Multipart | `multipartStatus`, `multipartAbort` |

Names follow each language's conventions (`UploadFile` in Go, `uploadFile` in TypeScript, `UploadFileAsync` in C#).
Errors share one hierarchy: configuration, authentication, TLS, reply (with a not-found subtype), no-upload,
unsupported, and cancellation.

## Testing the SDKs

Each SDK has unit tests plus integration tests that run against a live `ftpfastsrv` when
`FTPFAST_TEST_HOST` is set (and optionally `FTPFAST_TEST_PORT`, `FTPFAST_TEST_USER`, `FTPFAST_TEST_PASSWORD`,
`FTPFAST_TEST_INSECURE=1`). Start a server with the demo configuration, then:

```sh
export FTPFAST_TEST_HOST=127.0.0.1 FTPFAST_TEST_INSECURE=1
(cd golang && go test ./...)
(cd nodejs && npm install && npm test)
(cd .net && dotnet test)
```

or run `make clients-test` from the repository root. Without `FTPFAST_TEST_HOST` only the unit tests run.
