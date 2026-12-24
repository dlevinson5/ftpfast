package ftpfast

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultConfigMatchesSpec(t *testing.T) {
	c := DefaultConfig()
	if c.Host != "127.0.0.1" || c.Port != 2121 || !c.TLS || c.TLSMinVersion != "1.2" ||
		c.PartSizeMiB != 16 || c.UploadConcurrency != 16 || c.DownloadConcurrency != 16 ||
		c.DisableMultipart || !c.UseXmpExtensions || c.TimeoutMs != 30000 || c.InsecureSkipVerify {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestNormalize(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*FTPFastConfig)
		ok   bool
		chk  func(*FTPFastConfig) bool
	}{
		{"zero value fills defaults", func(c *FTPFastConfig) { *c = FTPFastConfig{} }, true,
			func(c *FTPFastConfig) bool {
				return c.Host == "127.0.0.1" && c.Port == 2121 && c.PartSizeMiB == 16 && c.UploadConcurrency == 16
			}},
		{"part size clamped up", func(c *FTPFastConfig) { c.PartSizeMiB = 1 }, true,
			func(c *FTPFastConfig) bool { return c.PartSizeMiB == 5 }},
		{"part size clamped down", func(c *FTPFastConfig) { c.PartSizeMiB = 99999 }, true,
			func(c *FTPFastConfig) bool { return c.PartSizeMiB == 5120 }},
		{"bad port", func(c *FTPFastConfig) { c.Port = 70000 }, false, nil},
		{"bad tls version", func(c *FTPFastConfig) { c.TLSMinVersion = "1.0" }, false, nil},
		{"tls 1.3", func(c *FTPFastConfig) { c.TLSMinVersion = "1.3" }, true,
			func(c *FTPFastConfig) bool { return c.tlsMin == 0x0304 }},
		{"missing password file", func(c *FTPFastConfig) { c.PasswordFile = "/nonexistent/pw" }, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.mod(&c)
			err := c.normalize()
			if tc.ok != (err == nil) {
				t.Fatalf("normalize error = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrConfig) {
				t.Fatalf("error %v does not match ErrConfig", err)
			}
			if tc.chk != nil && !tc.chk(&c) {
				t.Fatalf("check failed: %+v", c)
			}
		})
	}
}

func TestPasswordSources(t *testing.T) {
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := DefaultConfig()
	c.PasswordFile = pw
	if err := c.normalize(); err != nil || c.Password != "from-file" {
		t.Fatalf("password file: %q, %v", c.Password, err)
	}
	t.Setenv("FTPFAST_PASSWORD", "from-env")
	c = DefaultConfig()
	if err := c.normalize(); err != nil || c.Password != "from-env" {
		t.Fatalf("env password: %q, %v", c.Password, err)
	}
	c = DefaultConfig()
	c.Password = "explicit"
	c.PasswordFile = pw
	if err := c.normalize(); err != nil || c.Password != "explicit" {
		t.Fatalf("explicit password must win: %q, %v", c.Password, err)
	}
}

func TestErrorCategories(t *testing.T) {
	var err error = newReplyError(550, "550 No such file")
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrFTPFast) {
		t.Fatal("550 must match ErrNotFound and ErrFTPFast")
	}
	if errors.Is(newReplyError(530, "530 no"), ErrNotFound) {
		t.Fatal("530 must not match ErrNotFound")
	}
	var re *ReplyError
	if !errors.As(err, &re) || re.Code != 550 || re.Message != "No such file" {
		t.Fatalf("unexpected reply error %+v", re)
	}
	for _, c := range []error{ErrConfig, ErrAuthentication, ErrTLS, ErrNoUpload, ErrUnsupported, ErrAborted} {
		if !errors.Is(c, ErrFTPFast) {
			t.Fatalf("%v must match ErrFTPFast", c)
		}
	}
}

func TestPlanParts(t *testing.T) {
	if got := planParts(0, 10); len(got) != 0 {
		t.Fatalf("empty file must have no parts, got %v", got)
	}
	parts := planParts(25, 10)
	want := []partSpec{{1, 0, 10}, {2, 10, 10}, {3, 20, 5}}
	if len(parts) != len(want) {
		t.Fatalf("got %v", parts)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("part %d = %v, want %v", i, parts[i], want[i])
		}
	}
	if got := planParts(20, 10); len(got) != 2 || got[1].Size != 10 {
		t.Fatalf("exact multiple: %v", got)
	}
}

func TestParseListLine(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	e := parseListLine("-rw-r--r-- 1 ftp ftp      1048576 Dec 19 23:00 my file.bin", now)
	if e.Name != "my file.bin" || e.Size != 1048576 || e.IsDirectory || e.Permissions != "-rw-r--r--" {
		t.Fatalf("file entry: %+v", e)
	}
	if want := time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC); !e.ModifiedTime.Equal(want) {
		t.Fatalf("mtime = %v, want %v", e.ModifiedTime, want)
	}
	d := parseListLine("drwxr-xr-x 1 ftp ftp            0 Jan  2  2024 sub", now)
	if !d.IsDirectory || d.Name != "sub" || d.ModifiedTime.Year() != 2024 {
		t.Fatalf("dir entry: %+v", d)
	}
	// A future "recent" date belongs to the previous year.
	p := parseListLine("-rw-r--r-- 1 ftp ftp 1 Dec 30 10:00 old", now)
	if p.ModifiedTime.Year() != 2025 {
		t.Fatalf("future date should roll back a year: %v", p.ModifiedTime)
	}
	l := parseListLine("lrwxrwxrwx 1 ftp ftp 4 Dec 19 23:00 link -> target", now)
	if !l.IsSymlink || l.Name != "link" {
		t.Fatalf("symlink entry: %+v", l)
	}
	bad := parseListLine("garbage line", now)
	if bad.Name != "garbage line" || bad.Size != 0 {
		t.Fatalf("unparseable line: %+v", bad)
	}
}

func TestTrackerMonotonicAndFinalCallback(t *testing.T) {
	var calls []int64
	tr := &tracker{cb: func(done, total int64) { calls = append(calls, done) }, total: 10}
	tr.add(4)
	tr.add(6)
	tr.finish()
	if len(calls) != 2 || calls[1] != 10 {
		t.Fatalf("calls = %v (finish must not duplicate the final callback)", calls)
	}
	var zero []int64
	tz := &tracker{cb: func(done, total int64) { zero = append(zero, done+total) }, total: 0}
	tz.finish()
	if len(zero) != 1 {
		t.Fatalf("zero-byte transfers must report once, got %v", zero)
	}
}

func TestConnectFailureIsFTPFastError(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Port = 1 // nothing listens here
	cfg.TimeoutMs = 2000
	ff, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	if err := ff.Connect(context.Background()); !errors.Is(err, ErrFTPFast) {
		t.Fatalf("connect error %v should match ErrFTPFast", err)
	}
}

// ---- integration tests (need a running ftpfastsrv) ----

func integrationConfig(t *testing.T) FTPFastConfig {
	t.Helper()
	host := os.Getenv("FTPFAST_TEST_HOST")
	if host == "" {
		t.Skip("set FTPFAST_TEST_HOST (and optionally _PORT, _USER, _PASSWORD, _INSECURE) to run integration tests")
	}
	cfg := DefaultConfig()
	cfg.Host = host
	if p := os.Getenv("FTPFAST_TEST_PORT"); p != "" {
		cfg.Port, _ = strconv.Atoi(p)
	}
	cfg.Username = envOr("FTPFAST_TEST_USER", "test")
	cfg.Password = envOr("FTPFAST_TEST_PASSWORD", "password")
	cfg.InsecureSkipVerify = os.Getenv("FTPFAST_TEST_INSECURE") == "1"
	cfg.PartSizeMiB = 5
	cfg.UploadConcurrency = 4
	cfg.DownloadConcurrency = 4
	return cfg
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIntegrationControlOperations(t *testing.T) {
	cfg := integrationConfig(t)
	ff, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	ctx := context.Background()
	dir := "/sdk-go-ctl-" + strconv.FormatInt(time.Now().UnixNano(), 36)

	if err := ff.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if !ff.IsConnected() {
		t.Fatal("expected connected")
	}
	if ok, err := ff.SupportsMultipart(ctx); err != nil || !ok {
		t.Fatalf("SupportsMultipart = %v, %v", ok, err)
	}
	if err := ff.Noop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ff.MkdirAll(ctx, dir+"/a/b"); err != nil {
		t.Fatal(err)
	}
	if err := ff.MkdirAll(ctx, dir+"/a/b"); err != nil {
		t.Fatalf("MkdirAll must tolerate existing directories: %v", err)
	}
	if ok, _ := ff.Exists(ctx, dir+"/a"); !ok {
		t.Fatal("directory should exist")
	}
	if ok, _ := ff.Exists(ctx, dir+"/nope"); ok {
		t.Fatal("missing path should not exist")
	}

	data := []byte("hello ftpfast")
	if _, err := ff.UploadBytes(ctx, data, dir+"/a/hello one.txt", nil); err != nil {
		t.Fatal(err)
	}
	entries, err := ff.List(ctx, dir+"/a")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]FileEntry{}
	for _, e := range entries {
		found[e.Name] = e
	}
	if e, ok := found["hello one.txt"]; !ok || e.Size != int64(len(data)) || e.IsDirectory {
		t.Fatalf("listing = %+v", entries)
	}
	if !found["b"].IsDirectory {
		t.Fatalf("expected directory b in %+v", entries)
	}
	if names, err := ff.ListNames(ctx, dir+"/a"); err != nil || len(names) != 2 {
		t.Fatalf("ListNames = %v, %v", names, err)
	}
	if n, err := ff.Size(ctx, dir+"/a/hello one.txt"); err != nil || n != int64(len(data)) {
		t.Fatalf("Size = %d, %v", n, err)
	}
	if mt, err := ff.ModifiedTime(ctx, dir+"/a/hello one.txt"); err != nil || time.Since(mt) > 24*time.Hour {
		t.Fatalf("ModifiedTime = %v, %v", mt, err)
	}
	if err := ff.Rename(ctx, dir+"/a/hello one.txt", dir+"/a/two.txt"); err != nil {
		t.Fatal(err)
	}
	got, res, err := ff.DownloadBytes(ctx, dir+"/a/two.txt", nil)
	if err != nil || !bytes.Equal(got, data) || res.Mode != ModeStream {
		t.Fatalf("DownloadBytes = %q, %+v, %v", got, res, err)
	}
	if err := ff.Cwd(ctx, dir+"/a"); err != nil {
		t.Fatal(err)
	}
	if wd, err := ff.Pwd(ctx); err != nil || wd != dir+"/a" {
		t.Fatalf("Pwd = %q, %v", wd, err)
	}
	if err := ff.Cdup(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ff.Delete(ctx, dir+"/a/two.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := ff.Size(ctx, dir+"/a/two.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Size of deleted file should be ErrNotFound, got %v", err)
	}
	for _, d := range []string{dir + "/a/b", dir + "/a", dir} {
		if err := ff.Rmdir(ctx, d); err != nil {
			t.Fatalf("Rmdir %s: %v", d, err)
		}
	}
	if _, err := ff.MultipartAbort(ctx, dir+"/none"); !errors.Is(err, ErrNoUpload) {
		t.Fatalf("MultipartAbort with nothing in flight = %v, want ErrNoUpload", err)
	}
	if st, err := ff.MultipartStatus(ctx, dir+"/none"); err != nil || st != nil {
		t.Fatalf("MultipartStatus = %v, %v", st, err)
	}
	if err := ff.Close(); err != nil {
		t.Fatal(err)
	}
	if ff.IsConnected() {
		t.Fatal("expected disconnected after Close")
	}
}

func TestIntegrationTransfers(t *testing.T) {
	cfg := integrationConfig(t)
	ff, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	ctx := context.Background()
	tmp := t.TempDir()
	// 12 MiB + 123 bytes = 3 parts at 5 MiB.
	data := randomBytes(t, 12<<20+123)
	local := filepath.Join(tmp, "src.bin")
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	remote := "/sdk-go-xfer-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ".bin"
	defer func() { _ = ff.Delete(ctx, remote) }()

	var last atomic.Int64
	res, err := ff.UploadFile(ctx, local, remote, &TransferOptions{OnProgress: func(d, total int64) {
		if d < last.Load() {
			t.Errorf("progress went backwards: %d < %d", d, last.Load())
		}
		last.Store(d)
		if total != int64(len(data)) {
			t.Errorf("total = %d", total)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != ModeMultipart || res.Parts != 3 || res.BytesTransferred != int64(len(data)) || res.UploadID == "" {
		t.Fatalf("multipart upload result: %+v", res)
	}
	if last.Load() != int64(len(data)) {
		t.Fatalf("final progress = %d", last.Load())
	}
	if n, err := ff.Size(ctx, remote); err != nil || n != int64(len(data)) {
		t.Fatalf("remote size = %d, %v", n, err)
	}

	dl := filepath.Join(tmp, "nested", "dl.bin")
	dres, err := ff.DownloadFile(ctx, remote, dl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dres.Mode != ModeRange || dres.Parts != 3 {
		t.Fatalf("range download result: %+v", dres)
	}
	if got, _ := os.ReadFile(dl); !bytes.Equal(got, data) {
		t.Fatal("range download content mismatch")
	}
	if _, err := os.Stat(dl + ".ftpfast.part"); !os.IsNotExist(err) {
		t.Fatal("part file should be gone")
	}

	// Single-stream, both directions, via per-call override.
	single := &TransferOptions{Multipart: Bool(false)}
	remote2 := remote + ".single"
	defer func() { _ = ff.Delete(ctx, remote2) }()
	sres, err := ff.UploadFile(ctx, local, remote2, single)
	if err != nil || sres.Mode != ModeStream || sres.Parts != 1 {
		t.Fatalf("stream upload: %+v, %v", sres, err)
	}
	dl2 := filepath.Join(tmp, "dl2.bin")
	if sres, err = ff.DownloadFile(ctx, remote2, dl2, single); err != nil || sres.Mode != ModeStream {
		t.Fatalf("stream download: %+v, %v", sres, err)
	}
	if got, _ := os.ReadFile(dl2); !bytes.Equal(got, data) {
		t.Fatal("stream download content mismatch")
	}

	// Zero byte file through multipart.
	empty := remote + ".empty"
	defer func() { _ = ff.Delete(ctx, empty) }()
	if _, err := ff.UploadBytes(ctx, nil, empty, nil); err != nil {
		t.Fatalf("empty upload: %v", err)
	}
	if n, err := ff.Size(ctx, empty); err != nil || n != 0 {
		t.Fatalf("empty size = %d, %v", n, err)
	}

	// Missing file is ErrNotFound.
	if _, err := ff.DownloadFile(ctx, "/does-not-exist.bin", filepath.Join(tmp, "x.bin"), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("download of missing file = %v, want ErrNotFound", err)
	}
}

func TestIntegrationResumeAndAbort(t *testing.T) {
	cfg := integrationConfig(t)
	ff, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	ctx := context.Background()
	tmp := t.TempDir()
	data := randomBytes(t, 11<<20) // 3 parts of 5 MiB
	local := filepath.Join(tmp, "r.bin")
	if err := os.WriteFile(local, data, 0o600); err != nil {
		t.Fatal(err)
	}
	remote := "/sdk-go-resume-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ".bin"
	defer func() { _ = ff.Delete(ctx, remote) }()

	// Manually upload only part 2 so the server holds a partial upload.
	s, err := ff.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, partSize, err := s.mpInit(cfg.partSize(), int64(len(data)), remote)
	_ = s.close()
	if err != nil {
		t.Fatal(err)
	}
	parts := planParts(int64(len(data)), partSize)
	var sess *session
	if err := ff.uploadOnePart(ctx, &sess, bytes.NewReader(data), id, remote, parts[1]); err != nil {
		t.Fatal(err)
	}
	_ = sess.close()

	st, err := ff.MultipartStatus(ctx, remote)
	if err != nil || st == nil || st.UploadID != id || len(st.CompletedParts) != 1 || st.CompletedParts[0] != 2 {
		t.Fatalf("MultipartStatus = %+v, %v", st, err)
	}

	var progressed atomic.Int64
	res, err := ff.ResumeUpload(ctx, local, remote, &TransferOptions{OnProgress: func(d, _ int64) { progressed.Store(d) }})
	if err != nil {
		t.Fatal(err)
	}
	if res.UploadID != id || res.Mode != ModeMultipart || progressed.Load() != int64(len(data)) {
		t.Fatalf("resume result %+v progress=%d", res, progressed.Load())
	}
	dl := filepath.Join(tmp, "r.dl")
	if _, err := ff.DownloadFile(ctx, remote, dl, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dl); !bytes.Equal(got, data) {
		t.Fatal("resumed upload content mismatch")
	}

	// Start another partial upload and abort it.
	remote3 := remote + ".abort"
	s, err = ff.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id3, _, err := s.mpInit(cfg.partSize(), int64(len(data)), remote3)
	_ = s.close()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ff.MultipartAbort(ctx, remote3)
	if err != nil || got != id3 {
		t.Fatalf("MultipartAbort = %q, %v; want %q", got, err, id3)
	}
	if st, _ := ff.MultipartStatus(ctx, remote3); st != nil {
		t.Fatalf("status after abort = %+v", st)
	}
}

func TestIntegrationWrongPassword(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Password = "definitely-wrong"
	ff, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	if err := ff.Connect(context.Background()); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("Connect with a wrong password = %v, want ErrAuthentication", err)
	}
}

func TestIntegrationCancellation(t *testing.T) {
	cfg := integrationConfig(t)
	ff, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ff.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ff.UploadBytes(ctx, []byte("x"), "/sdk-go-cancel.txt", nil); !errors.Is(err, ErrAborted) {
		t.Fatalf("cancelled upload = %v, want ErrAborted", err)
	}
}
