# ftpfast Go client

```sh
go get github.com/dlevinson5/ftpfast/clients/golang@latest
```

The module lives in a repository subdirectory, so releases are git tags of the form `clients/golang/vX.Y.Z`
(created by the publish workflow). For a private repository set `GOPRIVATE=github.com/dlevinson5/ftpfast` and
configure git credentials (see [Installing from GitHub](../README.md#installing-from-github)).

Requires Go 1.21+. Standard library only. API reference: `go doc github.com/dlevinson5/ftpfast/clients/golang`
(every exported identifier is documented). The language independent contract is in
[docs/CLIENT_API_SPEC.md](../../docs/CLIENT_API_SPEC.md).

```go
package main

import (
	"context"
	"fmt"
	"log"

	ftpfast "github.com/dlevinson5/ftpfast/clients/golang"
)

func main() {
	ctx := context.Background()

	cfg := ftpfast.DefaultConfig() // start from the defaults, then override
	cfg.Host = "files.example.com"
	cfg.Username = "alice"
	cfg.Password = "secret"
	cfg.OnProgress = func(done, total int64) { fmt.Printf("\r%d / %d", done, total) }

	ff, err := ftpfast.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer ff.Close()

	res, err := ff.UploadFile(ctx, "./master.mov", "/ingest/master.mov", nil)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("\n%s: %d parts, %.1f MB/s\n", res.Mode, res.Parts, res.ThroughputMBps)

	entries, _ := ff.List(ctx, "/ingest")
	for _, e := range entries {
		fmt.Println(e.Name, e.Size)
	}
	_, err = ff.DownloadFile(ctx, "/ingest/master.mov", "./copy.mov", nil)
}
```

Notes:

- `ftpfast.DefaultConfig()` returns the command line client's defaults (TLS on, 16 MiB parts, 16 workers).
  A zero-value `FTPFastConfig` has TLS **off**, so always start from `DefaultConfig()`.
- Every I/O method takes a `context.Context`; cancelling it aborts the transfer with an error matching
  `ftpfast.ErrAborted` (and `context.Canceled`).
- Use `errors.Is(err, ftpfast.ErrNotFound)`, `ErrAuthentication`, `ErrTLS`, `ErrNoUpload`, `ErrUnsupported`,
  or `errors.As(err, &replyErr)` for `*ftpfast.ReplyError`. Every error matches `ftpfast.ErrFTPFast`.
- Per-call overrides go in `*ftpfast.TransferOptions`: `Multipart: ftpfast.Bool(false)` forces a single stream,
  `OnProgress` overrides the configured callback.
- `ResumeUpload` re-uses parts that the server already holds (verified by SHA-256) after an interrupted upload.

## Tests

```sh
go vet ./... && go test ./...                      # unit tests
FTPFAST_TEST_HOST=127.0.0.1 FTPFAST_TEST_PORT=2121 FTPFAST_TEST_INSECURE=1 go test -race ./...   # + integration
```
