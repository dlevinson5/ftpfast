package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ftpfast/internal/auth"
	"ftpfast/internal/config"
	"ftpfast/internal/ftp"
	"ftpfast/internal/manifest"
	"ftpfast/internal/multipart"
	"ftpfast/internal/telemetry"
)

type cliTestEnv struct {
	tmpDir   string
	flags    []string
	passFile string
	addr     string // host:port
	eng      *multipart.Engine
}

// args prepends the connection flags for the test server.
func (e *cliTestEnv) args(rest ...string) []string {
	return append(append([]string{}, e.flags...), rest...)
}

func startCLITestServer(t *testing.T) *cliTestEnv {
	t.Helper()
	tmp := t.TempDir()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(888),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certFile := filepath.Join(tmp, "server.crt")
	keyFile := filepath.Join(tmp, "server.key")
	cf, _ := os.Create(certFile)
	_ = pem.Encode(cf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = cf.Close()
	kb, _ := x509.MarshalECPrivateKey(priv)
	kf, _ := os.Create(keyFile)
	_ = pem.Encode(kf, &pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	_ = kf.Close()

	pwHash, err := auth.HashPassword("cli-secret", 4096, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := &config.ServerConfig{
		Server: config.ServerSection{
			ListenAddr:          "127.0.0.1:0",
			AllowPlaintextAuth:  false,
			IdleTimeout:         "10m",
			MaxConnections:      64,
			MaxConnectionsPerIP: 32,
			Extensions:          config.ExtensionsSection{MultipartAdvertise: true},
			TLS:                 config.TLSSection{MinVersion: "1.2", CertFile: certFile, KeyFile: keyFile},
			Passive:             config.PassiveSection{PortMin: 51650, PortMax: 51699},
		},
		Storage: config.StorageSection{
			RootDir:      filepath.Join(tmp, "srv-data"),
			SyncOnCommit: false,
		},
		Multipart: config.MultipartSection{
			DefaultPartSizeMiB:  5,
			UploadConcurrency:   4,
			DownloadConcurrency: 4,
			SlabBufferMiB:       32,
			SpillToDisk:         true,
			StateDir:            filepath.Join(tmp, "srv-state"),
			OrphanSweeper:       config.OrphanSweeperSection{Enabled: false, Interval: "1h", MaxAge: "24h"},
		},
		Users: []config.UserConfig{
			{
				Username:     "cliuser",
				PasswordHash: pwHash,
				HomeDir:      "prod/cli",
			},
		},
	}
	if err := srvCfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := telemetry.NewMetrics()
	log := telemetry.NewLogger(io.Discard, "json", "error")
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:            srvCfg.Multipart.StateDir,
		DefaultPartSize:     srvCfg.Multipart.DefaultPartSizeMiB << 20,
		UploadConcurrency:   4,
		DownloadConcurrency: 4,
		SlabBufferBytes:     32 << 20,
		SpillToDisk:         true,
	}, m, log)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ftp.NewServer(srvCfg, eng, m, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	host, portStr, _ := net.SplitHostPort(srv.Addr())

	passFile := filepath.Join(tmp, "pw.txt")
	if err := os.WriteFile(passFile, []byte("cli-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--host", host, "--port", portStr, "--user", "cliuser", "--password-file", passFile,
		"--insecure", "--no-progress", "--part-size-mib", "5", "--concurrency", "3",
		"--state-dir", tmp + "/client-state"}

	return &cliTestEnv{
		tmpDir:   tmp,
		flags:    flags,
		passFile: passFile,
		addr:     net.JoinHostPort(host, portStr),
		eng:      eng,
	}
}

func TestCLISubcommandsAndExitCodes(t *testing.T) {
	env := startCLITestServer(t)

	// 1. Bad password -> exit code 1 (auth error)
	badPassFile := filepath.Join(env.tmpDir, "badpw.txt")
	_ = os.WriteFile(badPassFile, []byte("wrong-pass\n"), 0o600)
	var out, errOut bytes.Buffer
	if code := runCLI(context.Background(), env.args("--password-file", badPassFile, "ls", "/"), &out, &errOut); code != 1 {
		t.Fatalf("wrong password exit code = %d (stderr=%s), want 1", code, errOut.String())
	}

	// 2. Missing remote file on get -> exit code 2 (transfer/storage error)
	out.Reset()
	errOut.Reset()
	if code := runCLI(context.Background(), env.args("get", "/does-not-exist.bin", filepath.Join(env.tmpDir, "nope.bin")), &out, &errOut); code != 2 {
		t.Fatalf("missing remote file exit code = %d (stderr=%s), want 2", code, errOut.String())
	}

	// 3. Pre-cancelled context during put -> exit code 3 (aborted)
	srcData := make([]byte, 11<<20) // 3 parts
	_, _ = rand.Read(srcData)
	srcFile := filepath.Join(env.tmpDir, "clip.mov")
	if err := os.WriteFile(srcFile, srcData, 0o600); err != nil {
		t.Fatal(err)
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	out.Reset()
	errOut.Reset()
	if code := runCLI(cancelledCtx, env.args("put", srcFile, "/aborted.mov"), &out, &errOut); code != 3 {
		t.Fatalf("cancelled put exit code = %d (stderr=%s), want 3", code, errOut.String())
	}

	// 4. Full CLI workflow: mkdir -p -> put -> ls -> get -> status -> abort -> rm
	for _, step := range [][]string{
		env.args("mkdir", "-p", "/ingest/clips"),
		env.args("put", srcFile, "/ingest/clips/clip.mov"),
	} {
		out.Reset()
		errOut.Reset()
		if code := runCLI(context.Background(), step, &out, &errOut); code != 0 {
			t.Fatalf("CLI %v failed code=%d stderr=%s", step, code, errOut.String())
		}
	}

	out.Reset()
	errOut.Reset()
	if code := runCLI(context.Background(), env.args("ls", "/ingest/clips"), &out, &errOut); code != 0 {
		t.Fatalf("ls failed: code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "clip.mov") {
		t.Fatalf("ls output missing clip.mov: %q", out.String())
	}

	dstFile := filepath.Join(env.tmpDir, "downloaded-clip.mov")
	out.Reset()
	errOut.Reset()
	if code := runCLI(context.Background(), env.args("get", "/ingest/clips/clip.mov", dstFile), &out, &errOut); code != 0 {
		t.Fatalf("get failed: code=%d stderr=%s", code, errOut.String())
	}
	gotData, err := os.ReadFile(dstFile)
	if err != nil || !bytes.Equal(gotData, srcData) {
		t.Fatalf("downloaded file mismatch: err=%v", err)
	}

	// Stage a server-side upload directly, verify `status` and `abort` subcommands
	_, err = env.eng.InitUpload("cliuser", "/ingest/staged.mov", filepath.Join(env.tmpDir, "srv-data/prod/cli/ingest/staged.mov"), manifest.MinPartSize, 10<<20)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := runCLI(context.Background(), env.args("status", "/ingest/staged.mov"), &out, &errOut); code != 0 {
		t.Fatalf("status failed: code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "/ingest/staged.mov") {
		t.Fatalf("status output missing path: %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := runCLI(context.Background(), env.args("abort", "/ingest/staged.mov"), &out, &errOut); code != 0 {
		t.Fatalf("abort failed: code=%d stderr=%s", code, errOut.String())
	}
	if env.eng.ActiveUploadsCount() != 0 {
		t.Fatalf("expected 0 active uploads after CLI abort, got %d", env.eng.ActiveUploadsCount())
	}

	out.Reset()
	errOut.Reset()
	if code := runCLI(context.Background(), env.args("rm", "/ingest/clips/clip.mov"), &out, &errOut); code != 0 {
		t.Fatalf("rm failed: code=%d stderr=%s", code, errOut.String())
	}
}

func TestInteractiveShell(t *testing.T) {
	env := startCLITestServer(t)
	work := t.TempDir()
	wd, _ := os.Getwd()
	defer func() { _ = os.Chdir(wd) }()

	big := make([]byte, 11<<20) // multipart: 3 parts
	_, _ = rand.Read(big)
	if err := os.WriteFile(filepath.Join(work, "big.bin"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("alpha"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("beta"), 0o600); err != nil {
		t.Fatal(err)
	}

	script := strings.Join([]string{
		"lcd " + work,
		"mkdir docs",
		"cd docs",
		"pwd",
		"put big.bin",
		"prompt",
		"mput *.txt",
		"rename a.txt c.txt",
		"size c.txt",
		"ls",
		"cdup",
		"cd docs",
		"mkdir sub",
		"rmdir sub",
		"get big.bin got.bin",
		"mget *.txt",
		"mdelete b.txt c.txt",
		"delete big.bin",
		"bogus",
		"quit",
	}, "\n") + "\n"

	old := stdin
	stdin = strings.NewReader(script)
	defer func() { stdin = old }()

	var out, errOut bytes.Buffer
	if code := runCLI(context.Background(), env.args("shell"), &out, &errOut); code != 0 {
		t.Fatalf("shell exit = %d (stderr=%s)", code, errOut.String())
	}
	got, err := os.ReadFile(filepath.Join(work, "got.bin"))
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("downloaded file mismatch (err=%v)", err)
	}
	for _, want := range []string{"Remote directory: /docs", "multipart", "213 5", "c.txt", "221 Goodbye."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("stdout missing %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(errOut.String(), "?Invalid command: bogus") {
		t.Errorf("expected invalid command message, got %q", errOut.String())
	}
	if c, _ := os.ReadFile(filepath.Join(work, "c.txt")); string(c) != "alpha" {
		t.Errorf("mget c.txt = %q, want alpha", c)
	}
}

func TestSplitArgs(t *testing.T) {
	got, err := splitArgs(`put "my file.txt" 'a b' c\ d` + "\n")
	if err != nil || len(got) != 4 || got[1] != "my file.txt" || got[2] != "a b" || got[3] != "c d" {
		t.Fatalf("splitArgs = %q, %v", got, err)
	}
	if _, err := splitArgs(`get "oops`); err == nil {
		t.Fatal("want unbalanced quote error")
	}
}

func TestShowConfig(t *testing.T) {
	env := startCLITestServer(t)
	var out, errOut bytes.Buffer
	if code := runCLI(context.Background(), env.args("--show-config"), &out, &errOut); code != 0 {
		t.Fatalf("exit = %d (stderr=%s)", code, errOut.String())
	}
	for _, want := range []string{`username: "cliuser"`, "part_size_mib: 5", "manifest_dir:", "tls: true"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "cli-secret") {
		t.Errorf("password leaked:\n%s", out.String())
	}
}

func TestPlainFTPTransfersWhenMultipartDisabled(t *testing.T) {
	env := startCLITestServer(t)
	data := make([]byte, 11<<20) // would be 3 parts with multipart
	_, _ = rand.Read(data)
	src := filepath.Join(env.tmpDir, "plain.bin")
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	args := env.args("--no-multipart")
	if code := runCLI(context.Background(), append(args, "put", src, "/plain.bin"), &out, &errOut); code != 0 {
		t.Fatalf("put exit = %d (stderr=%s)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "1 parts, stream") {
		t.Errorf("put should be single-stream: %s", out.String())
	}
	out.Reset()
	dst := filepath.Join(env.tmpDir, "plain.out")
	if code := runCLI(context.Background(), append(args, "get", "/plain.bin", dst), &out, &errOut); code != 0 {
		t.Fatalf("get exit = %d (stderr=%s)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "1 parts, stream") {
		t.Errorf("get should be single-stream: %s", out.String())
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, data) {
		t.Fatal("downloaded data mismatch")
	}

	// The shell toggle switches modes at runtime.
	out.Reset()
	old := stdin
	stdin = strings.NewReader("multipart off\nput " + src + " s1.bin\nmultipart on\nput " + src + " s2.bin\nquit\n")
	defer func() { stdin = old }()
	if code := runCLI(context.Background(), env.args("shell"), &out, &errOut); code != 0 {
		t.Fatalf("shell exit = %d (stderr=%s)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "[stream, 1 parts]") || !strings.Contains(out.String(), "[multipart, 3 parts]") {
		t.Errorf("shell toggle did not switch modes:\n%s", out.String())
	}
}

func TestURLCopyMoveListRemove(t *testing.T) {
	env := startCLITestServer(t)
	data := make([]byte, 11<<20)
	_, _ = rand.Read(data)
	src := filepath.Join(env.tmpDir, "u.bin")
	if err := os.WriteFile(src, data, 0o600); err != nil {
		t.Fatal(err)
	}
	base := "ftp://cliuser:cli-secret@" + env.addr
	run := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := runCLI(context.Background(), append(env.args(), args...), &out, &errOut); code != 0 {
			t.Fatalf("%v exit = %d (stderr=%s)", args, code, errOut.String())
		}
		return out.String()
	}

	if o := run("cp", src, base+"/dir/up.bin"); !strings.Contains(o, "3 parts, multipart") {
		t.Errorf("cp upload output: %s", o)
	}
	if o := run("cp", src, base+"/dir/"); !strings.Contains(o, "/dir/u.bin") {
		t.Errorf("trailing slash should keep the file name: %s", o)
	}
	if o := run("ls", base+"/dir"); !strings.Contains(o, "up.bin") || !strings.Contains(o, "u.bin") {
		t.Errorf("ls output: %s", o)
	}

	dl := filepath.Join(env.tmpDir, "dl.bin")
	run("cp", base+"/dir/up.bin", dl)
	if got, _ := os.ReadFile(dl); !bytes.Equal(got, data) {
		t.Fatal("download mismatch")
	}

	// server-to-server copy and same-server rename
	run("cp", base+"/dir/up.bin", base+"/copy.bin")
	run("mv", base+"/copy.bin", base+"/moved.bin")
	if o := run("ls", base+"/"); !strings.Contains(o, "moved.bin") || strings.Contains(o, "copy.bin") {
		t.Errorf("after mv: %s", o)
	}

	// local -> remote move removes the local source
	run("mv", src, base+"/fromlocal.bin")
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Error("mv should remove the local source")
	}
	run("rm", base+"/fromlocal.bin")
	if o := run("ls", base+"/"); strings.Contains(o, "fromlocal.bin") {
		t.Errorf("rm failed: %s", o)
	}

	// ftps:// with wrong password fails with the auth exit code
	var out, errOut bytes.Buffer
	if code := runCLI(context.Background(), env.args("ls", "ftps://cliuser:bad@"+env.addr+"/"), &out, &errOut); code != 1 {
		t.Errorf("bad URL password exit = %d, want 1", code)
	}
}

func TestFlagsOnlyNoConfigFile(t *testing.T) {
	env := startCLITestServer(t)
	t.Setenv("HOME", t.TempDir()) // no ~/.ftpfast.yaml
	host, port, _ := net.SplitHostPort(env.addr)
	src := filepath.Join(env.tmpDir, "flags.bin")
	if err := os.WriteFile(src, []byte("hello flags"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--host", host, "--port", port, "--user", "cliuser", "--password", "cli-secret",
		"--insecure", "--no-progress", "--upload-concurrency", "2", "--state-dir", filepath.Join(env.tmpDir, "st")}
	var out, errOut bytes.Buffer
	if code := runCLI(context.Background(), append(flags, "put", src, "/flags.bin"), &out, &errOut); code != 0 {
		t.Fatalf("put exit = %d (stderr=%s)", code, errOut.String())
	}
	out.Reset()
	if code := runCLI(context.Background(), append(flags, "ls", "/"), &out, &errOut); code != 0 || !strings.Contains(out.String(), "flags.bin") {
		t.Fatalf("ls exit = %d out=%s err=%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(env.tmpDir, "st")); err != nil {
		t.Errorf("--state-dir not used: %v", err)
	}
}
