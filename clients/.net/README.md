# ftpfast .NET client

Targets `netstandard2.1` and `net6.0`; the base class library only (no NuGet dependencies). XML documentation is
generated, so IntelliSense shows documentation for every type and member. The language independent contract is in
[docs/CLIENT_API_SPEC.md](../../docs/CLIENT_API_SPEC.md).

```sh
# one-time: add the GitHub Packages feed (token needs read:packages)
dotnet nuget add source https://nuget.pkg.github.com/dlevinson5/index.json \
  --name github-ftpfast --username <github-user> --password "$GITHUB_TOKEN" --store-password-in-clear-text
dotnet add package FtpFast
dotnet add reference path/to/ftpfast/clients/.net/src/FtpFast/FtpFast.csproj
```

```csharp
using FtpFast;

var config = new FTPFastConfig
{
    Host = "files.example.com",
    Username = "alice",
    Password = "secret",
    OnProgress = (done, total) => Console.Write($"\r{done} / {total}"),
};

await using var ff = new FTPFast(config);

var res = await ff.UploadFileAsync("./master.mov", "/ingest/master.mov");
Console.WriteLine($"\n{res.Mode}: {res.Parts} parts, {res.ThroughputMBps:F1} MB/s");

foreach (var e in await ff.ListAsync("/ingest")) Console.WriteLine($"{e.Name} {e.Size}");
await ff.DownloadFileAsync("/ingest/master.mov", "./copy.mov");
```

Notes:

- Every method that does I/O is `async` (suffix `Async`) and accepts a `CancellationToken`; cancellation throws
  `OperationCanceledException`.
- Per-call overrides go in `TransferOptions` (`Multipart = false` forces a single stream, `OnProgress`).
- All other errors derive from `FTPFastException`: `FTPFastConfigException`, `FTPFastAuthenticationException`,
  `FTPFastTlsException`, `FTPFastReplyException` (with the subtype `FTPFastNotFoundException` for `550`),
  `FTPFastNoUploadException`, `FTPFastUnsupportedException`.
- `ResumeUploadAsync` re-uses parts that the server already holds (verified by SHA-256) after an interrupted upload.
- The code is written in C# 8 so that it builds with any SDK from 3.1 on.

## Build and test

```sh
dotnet build FtpFast.sln
dotnet test                                    # unit tests (+ integration tests when FTPFAST_TEST_HOST is set)
FTPFAST_TEST_HOST=127.0.0.1 FTPFAST_TEST_PORT=2121 FTPFAST_TEST_INSECURE=1 dotnet test
```
