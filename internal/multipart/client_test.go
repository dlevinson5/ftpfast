package multipart_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"ftpfast/internal/auth"
	"ftpfast/internal/config"
	"ftpfast/internal/ftp"
	"ftpfast/internal/manifest"
	"ftpfast/internal/multipart"
	"ftpfast/internal/telemetry"
)

type e2eEnv struct {
	srv      *ftp.Server
	eng      *multipart.Engine
	metrics  *telemetry.Metrics
	host     string
	port     int
	tmpDir   string
	rootDir  string
	stateDir string
}

func startE2EServer(t *testing.T, advertiseXMP bool, pMin, pMax int) *e2eEnv {
	t.Helper()
	tmp := t.TempDir()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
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

	pwHash, err := auth.HashPassword("pass123", 4096, 1, 1)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.ServerConfig{
		Server: config.ServerSection{
			ListenAddr:          "127.0.0.1:0",
			AllowPlaintextAuth:  false,
			IdleTimeout:         "10m",
			MaxConnections:      128,
			MaxConnectionsPerIP: 64,
			Extensions: config.ExtensionsSection{
				MultipartAdvertise: advertiseXMP,
			},
			TLS: config.TLSSection{
				MinVersion: "1.2",
				CertFile:   certFile,
				KeyFile:    keyFile,
			},
			Passive: config.PassiveSection{
				PortMin: pMin,
				PortMax: pMax,
			},
		},
		Storage: config.StorageSection{
			RootDir:      filepath.Join(tmp, "data"),
			SyncOnCommit: false,
		},
		Multipart: config.MultipartSection{
			DefaultPartSizeMiB:  5,
			UploadConcurrency:   4,
			DownloadConcurrency: 4,
			SlabBufferMiB:       64,
			SpillToDisk:         true,
			StateDir:            filepath.Join(tmp, "srv-state"),
			OrphanSweeper: config.OrphanSweeperSection{
				Enabled:  false,
				Interval: "1h",
				MaxAge:   "24h",
			},
		},
		Users: []config.UserConfig{
			{
				Username:     "media",
				PasswordHash: pwHash,
				HomeDir:      "prod/ingest",
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := telemetry.NewMetrics()
	log := telemetry.NewLogger(io.Discard, "json", "error")
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:            cfg.Multipart.StateDir,
		DefaultPartSize:     cfg.Multipart.DefaultPartSizeMiB << 20,
		UploadConcurrency:   4,
		DownloadConcurrency: 4,
		SlabBufferBytes:     64 << 20,
		SpillToDisk:         true,
		SyncOnCommit:        false,
	}, m, log)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ftp.NewServer(cfg, eng, m, log)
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
	h, pStr, _ := net.SplitHostPort(srv.Addr())
	p, _ := strconv.Atoi(pStr)
	return &e2eEnv{
		srv:      srv,
		eng:      eng,
		metrics:  m,
		host:     h,
		port:     p,
		tmpDir:   tmp,
		rootDir:  cfg.Storage.RootDir,
		stateDir: cfg.Multipart.StateDir,
	}
}

func newTestCoordinator(t *testing.T, env *e2eEnv, useXMP bool, onProg func(done, total int64)) *multipart.ClientCoordinator {
	t.Helper()
	clientDir := filepath.Join(env.tmpDir, "client")
	coord, err := multipart.NewClientCoordinator(multipart.ClientOptions{
		Dial: ftp.DialOptions{
			Host:               env.host,
			Port:               env.port,
			Username:           "media",
			Password:           "pass123",
			UseTLS:             true,
			TLSMinVersion:      tls.VersionTLS12,
			InsecureSkipVerify: true,
			Timeout:            10 * time.Second,
		},
		PartSize:            manifest.MinPartSize, // 5 MiB
		UploadConcurrency:   4,
		DownloadConcurrency: 4,
		UseXMP:              useXMP,
		ManifestDir:         filepath.Join(clientDir, "manifests"),
		DBPath:              filepath.Join(clientDir, "resume.db"),
		Profile:             "default",
		OnProgress:          onProg,
	})
	if err != nil {
		t.Fatalf("NewClientCoordinator failed: %v", err)
	}
	return coord
}

func TestClientParallelUploadAndDownload(t *testing.T) {
	env := startE2EServer(t, true, 51300, 51349)
	coord := newTestCoordinator(t, env, true, nil)

	srcData := make([]byte, 18<<20) // 18 MiB -> 4 parts
	if _, err := rand.Read(srcData); err != nil {
		t.Fatal(err)
	}
	localSrc := filepath.Join(env.tmpDir, "src.mov")
	if err := os.WriteFile(localSrc, srcData, 0o600); err != nil {
		t.Fatal(err)
	}

	upRes, err := coord.Upload(context.Background(), localSrc, "/movies/master 18m.mov")
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if upRes.Bytes != int64(len(srcData)) {
		t.Fatalf("Upload Bytes = %d, want %d", upRes.Bytes, len(srcData))
	}
	if env.metrics.Snapshot().PartsUploaded < 4 {
		t.Fatalf("PartsUploaded = %d, want >= 4", env.metrics.Snapshot().PartsUploaded)
	}

	localDst := filepath.Join(env.tmpDir, "downloaded.mov")
	dlRes, err := coord.Download(context.Background(), "/movies/master 18m.mov", localDst, false)
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	if dlRes.Bytes != int64(len(srcData)) {
		t.Fatalf("Download Bytes = %d, want %d", dlRes.Bytes, len(srcData))
	}
	got, err := os.ReadFile(localDst)
	if err != nil || !bytes.Equal(got, srcData) {
		t.Fatalf("downloaded file mismatch: err=%v len=%d", err, len(got))
	}
}

func TestClientZeroByteUploadAndDownload(t *testing.T) {
	env := startE2EServer(t, true, 51350, 51389)
	emptySrc := filepath.Join(env.tmpDir, "empty.dat")
	if err := os.WriteFile(emptySrc, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// X-MP mode
	coordXMP := newTestCoordinator(t, env, true, nil)
	if _, err := coordXMP.Upload(context.Background(), emptySrc, "/empty-xmp.dat"); err != nil {
		t.Fatalf("X-MP zero-byte upload failed: %v", err)
	}
	dst1 := filepath.Join(env.tmpDir, "dl-empty1.dat")
	if _, err := coordXMP.Download(context.Background(), "/empty-xmp.dat", dst1, false); err != nil {
		t.Fatalf("X-MP zero-byte download failed: %v", err)
	}
	st1, err := os.Stat(dst1)
	if err != nil || st1.Size() != 0 {
		t.Fatalf("dl-empty1 stat = (%v, %v)", st1, err)
	}

	// Legacy mode (UseXMP: false)
	coordLegacy := newTestCoordinator(t, env, false, nil)
	if _, err := coordLegacy.Upload(context.Background(), emptySrc, "/empty-legacy.dat"); err != nil {
		t.Fatalf("legacy zero-byte upload failed: %v", err)
	}
	dst2 := filepath.Join(env.tmpDir, "dl-empty2.dat")
	if _, err := coordLegacy.Download(context.Background(), "/empty-legacy.dat", dst2, false); err != nil {
		t.Fatalf("legacy zero-byte download failed: %v", err)
	}
	st2, err := os.Stat(dst2)
	if err != nil || st2.Size() != 0 {
		t.Fatalf("dl-empty2 stat = (%v, %v)", st2, err)
	}
}

func TestClientInterruptedUploadAndResume(t *testing.T) {
	env := startE2EServer(t, true, 51390, 51439)

	// Concurrency=1 during first attempt so cancellation after 2 parts is deterministic!
	ctx, cancel := context.WithCancel(context.Background())
	var partsObserved atomic.Int64
	clientDir := filepath.Join(env.tmpDir, "client-resume")
	coord1, err := multipart.NewClientCoordinator(multipart.ClientOptions{
		Dial: ftp.DialOptions{
			Host:               env.host,
			Port:               env.port,
			Username:           "media",
			Password:           "pass123",
			UseTLS:             true,
			TLSMinVersion:      tls.VersionTLS12,
			InsecureSkipVerify: true,
			Timeout:            10 * time.Second,
		},
		PartSize:            manifest.MinPartSize, // 5 MiB
		UploadConcurrency:   1,
		DownloadConcurrency: 2,
		UseXMP:              true,
		ManifestDir:         filepath.Join(clientDir, "manifests"),
		DBPath:              filepath.Join(clientDir, "resume.db"),
		Profile:             "default",
		OnProgress: func(done, total int64) {
			if done >= 2*manifest.MinPartSize && partsObserved.CompareAndSwap(0, 1) {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srcData := make([]byte, 20<<20) // 4 parts of 5 MiB
	if _, err := rand.Read(srcData); err != nil {
		t.Fatal(err)
	}
	localSrc := filepath.Join(env.tmpDir, "resume-me.bin")
	if err := os.WriteFile(localSrc, srcData, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = coord1.Upload(ctx, localSrc, "/resume-me.bin")
	if !errors.Is(err, multipart.ErrAborted) {
		t.Fatalf("expected ErrAborted on cancelled Upload, got %v", err)
	}

	uploadedBefore := env.metrics.Snapshot().PartsUploaded
	if uploadedBefore != 2 {
		t.Fatalf("uploadedBefore = %d, want 2", uploadedBefore)
	}

	// Destination must not exist yet on server
	serverFinal := filepath.Join(env.rootDir, "prod", "ingest", "resume-me.bin")
	if _, statErr := os.Stat(serverFinal); !os.IsNotExist(statErr) {
		t.Fatalf("destination file must not exist before Resume finishes")
	}

	// Resume uploads ONLY the remaining 2 parts
	results, err := coord1.Resume(context.Background(), localSrc, "/resume-me.bin")
	if err != nil || len(results) != 1 {
		t.Fatalf("Resume failed: results=%v err=%v", results, err)
	}
	uploadedAfter := env.metrics.Snapshot().PartsUploaded
	if uploadedAfter-uploadedBefore != 2 {
		t.Fatalf("Resume uploaded %d parts, want exactly 2", uploadedAfter-uploadedBefore)
	}

	got, err := os.ReadFile(serverFinal)
	if err != nil || !bytes.Equal(got, srcData) {
		t.Fatalf("resumed file content mismatch: err=%v", err)
	}
}

func TestClientResumeDetectsModifiedLocalFile(t *testing.T) {
	env := startE2EServer(t, true, 51440, 51489)

	ctx, cancel := context.WithCancel(context.Background())
	var cancelled atomic.Bool
	clientDir := filepath.Join(env.tmpDir, "client-mod")
	coord, err := multipart.NewClientCoordinator(multipart.ClientOptions{
		Dial: ftp.DialOptions{
			Host:               env.host,
			Port:               env.port,
			Username:           "media",
			Password:           "pass123",
			UseTLS:             true,
			TLSMinVersion:      tls.VersionTLS12,
			InsecureSkipVerify: true,
			Timeout:            10 * time.Second,
		},
		PartSize:          manifest.MinPartSize,
		UploadConcurrency: 1,
		UseXMP:            true,
		ManifestDir:       filepath.Join(clientDir, "manifests"),
		DBPath:            filepath.Join(clientDir, "resume.db"),
		Profile:           "default",
		OnProgress: func(done, total int64) {
			if done >= manifest.MinPartSize && cancelled.CompareAndSwap(false, true) {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srcData := make([]byte, 15<<20) // 3 parts of 5 MiB
	if _, err := rand.Read(srcData); err != nil {
		t.Fatal(err)
	}
	localSrc := filepath.Join(env.tmpDir, "mutated.bin")
	if err := os.WriteFile(localSrc, srcData, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = coord.Upload(ctx, localSrc, "/mutated.bin")
	if !errors.Is(err, multipart.ErrAborted) {
		t.Fatalf("expected ErrAborted, got %v", err)
	}

	// Mutate bytes inside ALREADY-uploaded part 1 before calling Resume!
	srcData[0] ^= 0xff
	srcData[1024] ^= 0xaa
	if err := os.WriteFile(localSrc, srcData, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := coord.Resume(context.Background(), localSrc, "/mutated.bin"); err != nil {
		t.Fatalf("Resume after local mutation failed: %v", err)
	}

	serverFinal := filepath.Join(env.rootDir, "prod", "ingest", "mutated.bin")
	got, err := os.ReadFile(serverFinal)
	if err != nil || !bytes.Equal(got, srcData) {
		t.Fatalf("resumed file after mutation did not match updated local file!")
	}
}

func TestClientAbortAndLegacyFallback(t *testing.T) {
	// 1. Test explicit Abort clearing server & client state
	envXMP := startE2EServer(t, true, 51490, 51529)
	ctx, cancel := context.WithCancel(context.Background())
	coord := newTestCoordinator(t, envXMP, true, func(done, total int64) {
		if done >= manifest.MinPartSize {
			cancel()
		}
	})

	data := make([]byte, 12<<20)
	_, _ = rand.Read(data)
	srcPath := filepath.Join(envXMP.tmpDir, "abort-me.bin")
	_ = os.WriteFile(srcPath, data, 0o600)
	_, _ = coord.Upload(ctx, srcPath, "/abort-me.bin")

	rep, entries, err := coord.Status(context.Background(), "/abort-me.bin")
	if err != nil || rep == nil || len(entries) == 0 {
		t.Fatalf("Status before Abort: rep=%v entries=%v err=%v", rep, entries, err)
	}

	abortedID, err := coord.Abort(context.Background(), "/abort-me.bin")
	if err != nil || abortedID == "" {
		t.Fatalf("Abort failed: id=%q err=%v", abortedID, err)
	}
	if envXMP.eng.ActiveUploadsCount() != 0 {
		t.Fatalf("server ActiveUploadsCount = %d after Abort, want 0", envXMP.eng.ActiveUploadsCount())
	}
	_, entriesAfter, _ := coord.Status(context.Background(), "")
	if len(entriesAfter) != 0 {
		t.Fatalf("expected 0 local resume entries after Abort, got %d", len(entriesAfter))
	}

	// 2. Test legacy fallback against server with multipart_advertise: false
	envLegacy := startE2EServer(t, false, 51530, 51569)
	coordFallback := newTestCoordinator(t, envLegacy, true, nil)
	if _, err := coordFallback.Upload(context.Background(), srcPath, "/legacy-dir/file.bin"); err != nil {
		t.Fatalf("legacy fallback Upload failed: %v", err)
	}
	dlLegacy := filepath.Join(envLegacy.tmpDir, "dl-legacy.bin")
	if _, err := coordFallback.Download(context.Background(), "/legacy-dir/file.bin", dlLegacy, false); err != nil {
		t.Fatalf("legacy fallback Download failed: %v", err)
	}
	gotLegacy, err := os.ReadFile(dlLegacy)
	if err != nil || !bytes.Equal(gotLegacy, data) {
		t.Fatalf("legacy fallback data mismatch")
	}
}

func TestClientAbortPreservesManifestOnAuthFailureAndSizeChangeResume(t *testing.T) {
	env := startE2EServer(t, true, 51780, 51819)
	clientDir := filepath.Join(env.tmpDir, "client-preserve")
	mkCoord := func(pw string, onProg func(done, total int64)) *multipart.ClientCoordinator {
		c, err := multipart.NewClientCoordinator(multipart.ClientOptions{
			Dial: ftp.DialOptions{
				Host:               env.host,
				Port:               env.port,
				Username:           "media",
				Password:           pw,
				UseTLS:             true,
				TLSMinVersion:      tls.VersionTLS12,
				InsecureSkipVerify: true,
				Timeout:            5 * time.Second,
			},
			PartSize:          manifest.MinPartSize,
			UploadConcurrency: 1,
			UseXMP:            true,
			ManifestDir:       filepath.Join(clientDir, "manifests"),
			DBPath:            filepath.Join(clientDir, "resume.db"),
			Profile:           "default",
			OnProgress:        onProg,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	ctx, cancel := context.WithCancel(context.Background())
	coordGood := mkCoord("pass123", func(done, total int64) {
		if done >= manifest.MinPartSize {
			cancel()
		}
	})
	srcData := make([]byte, 12<<20)
	_, _ = rand.Read(srcData)
	srcPath := filepath.Join(env.tmpDir, "preserve.bin")
	_ = os.WriteFile(srcPath, srcData, 0o600)
	_, _ = coordGood.Upload(ctx, srcPath, "/preserve.bin")

	// Abort with bad password must fail AND preserve local resume entry!
	coordBad := mkCoord("wrong-pass", nil)
	if _, err := coordBad.Abort(context.Background(), "/preserve.bin"); err == nil {
		t.Fatalf("expected Abort with wrong password to fail")
	}
	_, entries, _ := coordGood.Status(context.Background(), "")
	if len(entries) != 1 {
		t.Fatalf("Abort failure clobbered local resume manifest! entries = %d, want 1", len(entries))
	}

	// Grow local file size before Resume -> must restart via MPINIT and upload full new file
	extra := make([]byte, 2<<20)
	_, _ = rand.Read(extra)
	grown := append(srcData, extra...)
	if err := os.WriteFile(srcPath, grown, 0o600); err != nil {
		t.Fatal(err)
	}
	coordResume := mkCoord("pass123", nil)
	if _, err := coordResume.Resume(context.Background(), srcPath, "/preserve.bin"); err != nil {
		t.Fatalf("Resume after file size growth failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(env.rootDir, "prod", "ingest", "preserve.bin"))
	if err != nil || !bytes.Equal(got, grown) {
		t.Fatalf("resumed grown file mismatch: err=%v len=%d want=%d", err, len(got), len(grown))
	}
}

func TestClientDownloadResumeChecksMDTM(t *testing.T) {
	env := startE2EServer(t, true, 51820, 51859)

	orig := make([]byte, 15<<20)
	_, _ = rand.Read(orig)
	serverFile := filepath.Join(env.rootDir, "prod", "ingest", "movie.bin")
	if err := os.MkdirAll(filepath.Dir(serverFile), 0o755); err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.WriteFile(serverFile, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(serverFile, t1, t1)

	clientDir := filepath.Join(env.tmpDir, "client-dl-mdtm")
	ctx, cancel := context.WithCancel(context.Background())
	var cancelled atomic.Bool
	coord, err := multipart.NewClientCoordinator(multipart.ClientOptions{
		Dial: ftp.DialOptions{
			Host:               env.host,
			Port:               env.port,
			Username:           "media",
			Password:           "pass123",
			UseTLS:             true,
			TLSMinVersion:      tls.VersionTLS12,
			InsecureSkipVerify: true,
			Timeout:            5 * time.Second,
		},
		PartSize:            manifest.MinPartSize,
		DownloadConcurrency: 1,
		ManifestDir:         filepath.Join(clientDir, "manifests"),
		DBPath:              filepath.Join(clientDir, "resume.db"),
		OnProgress: func(done, total int64) {
			if done >= manifest.MinPartSize && cancelled.CompareAndSwap(false, true) {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	localDst := filepath.Join(env.tmpDir, "movie-dl.bin")
	_, err = coord.Download(ctx, "/movie.bin", localDst, false)
	if !errors.Is(err, multipart.ErrAborted) {
		t.Fatalf("expected ErrAborted on interrupted Download, got %v", err)
	}

	// Replace remote file with DIFFERENT content of the EXACT SAME SIZE and newer ModTime!
	replaced := make([]byte, len(orig))
	_, _ = rand.Read(replaced)
	t2 := t1.Add(5 * time.Minute)
	if err := os.WriteFile(serverFile, replaced, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(serverFile, t2, t2)

	coord2, err := multipart.NewClientCoordinator(multipart.ClientOptions{
		Dial: ftp.DialOptions{
			Host:               env.host,
			Port:               env.port,
			Username:           "media",
			Password:           "pass123",
			UseTLS:             true,
			TLSMinVersion:      tls.VersionTLS12,
			InsecureSkipVerify: true,
			Timeout:            5 * time.Second,
		},
		PartSize:            manifest.MinPartSize,
		DownloadConcurrency: 2,
		ManifestDir:         filepath.Join(clientDir, "manifests"),
		DBPath:              filepath.Join(clientDir, "resume.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coord2.Download(context.Background(), "/movie.bin", localDst, true); err != nil {
		t.Fatalf("resumed Download after remote replacement failed: %v", err)
	}
	got, err := os.ReadFile(localDst)
	if err != nil || !bytes.Equal(got, replaced) {
		t.Fatalf("resumed Download stitched stale part 1 instead of detecting MDTM change!")
	}
}

func TestClientLegacyServerWithoutSIZEAndLegacyResume(t *testing.T) {
	// Minimal RFC 959 plaintext FTP stub without X-MP and with configurable SIZE support
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var allowSize atomic.Bool
	var storeMu atomic.Pointer[[]byte]
	initBlob := []byte("legacy-download-without-size-command-payload")
	storeMu.Store(&initBlob)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.WriteString(conn, "220 legacy ready\r\n")
				var pasv net.Listener
				var rest int64
				buf := make([]byte, 4096)
				var lineBuf []byte
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						lineBuf = append(lineBuf, buf[:n]...)
						for {
							idx := bytes.IndexByte(lineBuf, '\n')
							if idx < 0 {
								break
							}
							line := string(bytes.TrimRight(lineBuf[:idx], "\r\n"))
							lineBuf = lineBuf[idx+1:]
							verb, arg, _ := bytes.Cut([]byte(line), []byte(" "))
							switch string(verb) {
							case "USER":
								_, _ = io.WriteString(conn, "331 ok\r\n")
							case "PASS":
								_, _ = io.WriteString(conn, "230 logged in\r\n")
							case "TYPE":
								_, _ = io.WriteString(conn, "200 binary\r\n")
							case "FEAT":
								_, _ = io.WriteString(conn, "211-Features:\r\n PASV\r\n EPSV\r\n REST STREAM\r\n211 End\r\n")
							case "SIZE":
								if !allowSize.Load() {
									_, _ = io.WriteString(conn, "502 SIZE not implemented\r\n")
								} else {
									cur := *storeMu.Load()
									_, _ = io.WriteString(conn, "213 "+strconv.Itoa(len(cur))+"\r\n")
								}
							case "MDTM":
								_, _ = io.WriteString(conn, "502 MDTM not implemented\r\n")
							case "EPSV":
								pasv, _ = net.Listen("tcp", "127.0.0.1:0")
								p := pasv.Addr().(*net.TCPAddr).Port
								_, _ = io.WriteString(conn, "229 Entering Extended Passive Mode (|||"+strconv.Itoa(p)+"|)\r\n")
							case "REST":
								rest, _ = strconv.ParseInt(string(arg), 10, 64)
								_, _ = io.WriteString(conn, "350 Restarting\r\n")
							case "RETR":
								_, _ = io.WriteString(conn, "150 Opening data\r\n")
								dc, _ := pasv.Accept()
								_ = pasv.Close()
								cur := *storeMu.Load()
								_, _ = dc.Write(cur[rest:])
								rest = 0
								_ = dc.Close()
								_, _ = io.WriteString(conn, "226 Done\r\n")
							case "STOR":
								_, _ = io.WriteString(conn, "150 Opening data\r\n")
								dc, _ := pasv.Accept()
								_ = pasv.Close()
								incoming, _ := io.ReadAll(dc)
								_ = dc.Close()
								cur := *storeMu.Load()
								next := append(append([]byte{}, cur[:rest]...), incoming...)
								storeMu.Store(&next)
								rest = 0
								_, _ = io.WriteString(conn, "226 Stored\r\n")
							case "QUIT":
								_, _ = io.WriteString(conn, "221 Bye\r\n")
								return
							default:
								_, _ = io.WriteString(conn, "502 Unsupported\r\n")
							}
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()

	tmp := t.TempDir()
	host, pStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(pStr)
	coord, err := multipart.NewClientCoordinator(multipart.ClientOptions{
		Dial: ftp.DialOptions{
			Host:     host,
			Port:     port,
			Username: "u",
			Password: "p",
			UseTLS:   false,
			Timeout:  5 * time.Second,
		},
		PartSize:            manifest.MinPartSize,
		UploadConcurrency:   2,
		DownloadConcurrency: 2,
		UseXMP:              true,
		ManifestDir:         filepath.Join(tmp, "manifests"),
		DBPath:              filepath.Join(tmp, "resume.db"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Download succeeds via single-stream RETR fallback even when SIZE returns 502!
	dlOut := filepath.Join(tmp, "no-size-dl.bin")
	if _, err := coord.Download(context.Background(), "/legacy.bin", dlOut, false); err != nil {
		t.Fatalf("Download when SIZE returns 502 failed: %v", err)
	}
	gotDL, _ := os.ReadFile(dlOut)
	if !bytes.Equal(gotDL, initBlob) {
		t.Fatalf("legacy no-SIZE download mismatch: got %q", string(gotDL))
	}

	// 2. Legacy upload resume via SIZE + REST when server has partial prefix on disk
	allowSize.Store(true)
	fullUpload := bytes.Repeat([]byte("LEGACY-RESUME-"), 5000)
	partial := append([]byte{}, fullUpload[:10000]...)
	storeMu.Store(&partial)

	localUpload := filepath.Join(tmp, "legacy-up.bin")
	_ = os.WriteFile(localUpload, fullUpload, 0o600)

	// Record an interrupted legacy upload in resume.db by cancelling an initial upload attempt,
	// then restore server partial bytes and call Resume!
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = coord.Upload(cancelCtx, localUpload, "/legacy-up.bin")
	storeMu.Store(&partial)

	if _, err := coord.Resume(context.Background(), localUpload, "/legacy-up.bin"); err != nil {
		t.Fatalf("legacy SIZE+REST Resume failed: %v", err)
	}
	if !bytes.Equal(*storeMu.Load(), fullUpload) {
		t.Fatalf("legacy resumed server content len=%d, want %d", len(*storeMu.Load()), len(fullUpload))
	}
}
