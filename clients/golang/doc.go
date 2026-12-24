// Package ftpfast is the Go client SDK for ftpfast servers (ftpfastsrv).
//
// It provides a single controller type, [FTPFast], configured with an
// [FTPFastConfig]. The controller supports every standard FTP/FTPS operation
// (list, mkdir, rename, delete, size, ...) and the multipart delivery verbs
// (SITE MPINIT, MPPART, MPCOMPLETE, MPSTATUS and MPABORT), which split a file
// into SHA-256 verified parts that are sent over many parallel connections.
// When a server does not advertise the X-MP extension the SDK transparently
// falls back to ordinary single-stream STOR and RETR.
//
// The API is specified in docs/CLIENT_API_SPEC.md and is identical, up to
// language naming conventions, in the .NET and Node.js SDKs.
//
// Basic usage:
//
//	cfg := ftpfast.DefaultConfig()
//	cfg.Host = "files.example.com"
//	cfg.Username = "alice"
//	cfg.Password = "secret"
//
//	ff, err := ftpfast.New(cfg)
//	if err != nil {
//		log.Fatal(err)
//	}
//	defer ff.Close()
//
//	res, err := ff.UploadFile(ctx, "./master.mov", "/ingest/master.mov", nil)
//	if err != nil {
//		log.Fatal(err)
//	}
//	fmt.Printf("%s: %d parts in %d ms\n", res.Mode, res.Parts, res.DurationMs)
//
// The package uses only the Go standard library.
package ftpfast
