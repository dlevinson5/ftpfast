package main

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
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"ftpfast/internal/auth"
	"ftpfast/internal/ftp"
)

func writeTestCertPair(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(777),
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
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	cf, _ := os.Create(certPath)
	_ = pem.Encode(cf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = cf.Close()
	kb, _ := x509.MarshalECPrivateKey(priv)
	kf, _ := os.Create(keyPath)
	_ = pem.Encode(kf, &pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	_ = kf.Close()
	return certPath, keyPath
}

func reserveFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestDaemonHashPasswordAndLifecycle(t *testing.T) {
	// 1. Verify --hash-password produces a verifiable Argon2id PHC string
	var out, errOut bytes.Buffer
	code := runDaemon(context.Background(), []string{"--hash-password"}, strings.NewReader("hunter2\n"), &out, &errOut, nil)
	if code != 0 {
		t.Fatalf("--hash-password exit = %d, stderr=%s", code, errOut.String())
	}
	phc := strings.TrimSpace(out.String())
	ok, err := auth.VerifyPassword("hunter2", phc)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword(%q) = (%v, %v)", phc, ok, err)
	}

	// 2. Start daemon with config, verify /healthz, SIGHUP live reload, and graceful shutdown
	tmp := t.TempDir()
	certFile, keyFile := writeTestCertPair(t, tmp)
	ftpPort := reserveFreePort(t)
	healthPort := reserveFreePort(t)

	pw1, err := auth.HashPassword("pass-one", 4096, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	pw2, err := auth.HashPassword("pass-two", 4096, 1, 1)
	if err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "ftpfastd.yaml")
	writeConfig := func(withSecondUser bool) {
		usersBlock := fmt.Sprintf(`users:
  - username: "user1"
    password_hash: %q
    home_dir: "prod/u1"
`, pw1)
		if withSecondUser {
			usersBlock += fmt.Sprintf(`  - username: "user2"
    password_hash: %q
    home_dir: "prod/u2"
`, pw2)
		}
		yaml := fmt.Sprintf(`server:
  listen_addr: "127.0.0.1:%d"
  allow_plaintext_auth: false
  idle_timeout: "5m"
  max_connections: 32
  max_connections_per_ip: 16
  extensions:
    multipart_advertise: true
  tls:
    min_version: "1.2"
    cert_file: %q
    key_file: %q
  passive:
    port_min: 51600
    port_max: 51639
storage:
  root_dir: %q
  sync_on_commit: false
multipart:
  default_part_size_mib: 5
  upload_concurrency: 4
  download_concurrency: 4
  slab_buffer_mib: 32
  spill_to_disk: true
  state_dir: %q
  orphan_sweeper:
    enabled: true
    interval: "1h"
    max_age: "24h"
    dry_run: false
%stelemetry:
  health_listen_addr: "127.0.0.1:%d"
  log_format: "json"
  log_level: "info"
`, ftpPort, certFile, keyFile, filepath.Join(tmp, "data"), filepath.Join(tmp, "state"), usersBlock, healthPort)
		if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(false)

	ctx := t.Context()
	sigCh := make(chan os.Signal, 2)
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runDaemon(ctx, []string{"--config", cfgPath}, strings.NewReader(""), io.Discard, io.Discard, sigCh)
	}()

	// Wait for /healthz to respond 200
	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", healthPort)
	deadline := time.Now().Add(4 * time.Second)
	for {
		resp, hErr := http.Get(healthURL)
		if hErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon /healthz never became ready: %v", hErr)
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Reload via SIGHUP adding user2
	writeConfig(true)
	sigCh <- syscall.SIGHUP

	// Poll until user2 login succeeds
	reloadDeadline := time.Now().Add(3 * time.Second)
	for {
		cl, dErr := ftp.Dial(context.Background(), ftp.DialOptions{
			Host:               "127.0.0.1",
			Port:               ftpPort,
			Username:           "user2",
			Password:           "pass-two",
			UseTLS:             true,
			TLSMinVersion:      tls.VersionTLS12,
			InsecureSkipVerify: true,
			Timeout:            2 * time.Second,
		})
		if dErr == nil {
			_ = cl.Close()
			break
		}
		if time.Now().After(reloadDeadline) {
			t.Fatalf("user2 login after SIGHUP reload failed: %v", dErr)
		}
		time.Sleep(40 * time.Millisecond)
	}

	// Graceful SIGTERM shutdown -> exit code 0
	sigCh <- syscall.SIGTERM
	select {
	case exitCode := <-doneCh:
		if exitCode != 0 {
			t.Fatalf("daemon exitCode = %d, want 0", exitCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("daemon did not shut down within 5s after SIGTERM")
	}
}
