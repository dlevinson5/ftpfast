package ftp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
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

func generateTestCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")

	certOut, err := os.Create(certPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = certOut.Close()

	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyOut, err := os.Create(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
	_ = keyOut.Close()

	return certPath, keyPath
}

type testServerEnv struct {
	srv      *ftp.Server
	eng      *multipart.Engine
	metrics  *telemetry.Metrics
	addr     string
	rootDir  string
	stateDir string
	cfg      *config.ServerConfig
}

func startTestFTPServer(t *testing.T, modify func(*config.ServerConfig)) *testServerEnv {
	t.Helper()
	tmp := t.TempDir()
	certFile, keyFile := generateTestCert(t, tmp)
	pwHash, err := auth.HashPassword("secret123", 4096, 1, 1)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.ServerConfig{
		Server: config.ServerSection{
			ListenAddr:          "127.0.0.1:0",
			AllowPlaintextAuth:  false,
			IdleTimeout:         "10m",
			MaxConnections:      64,
			MaxConnectionsPerIP: 16,
			Extensions: config.ExtensionsSection{
				MultipartAdvertise: true,
			},
			TLS: config.TLSSection{
				MinVersion: "1.2",
				CertFile:   certFile,
				KeyFile:    keyFile,
			},
			Passive: config.PassiveSection{
				PortMin: 51100,
				PortMax: 51149,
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
			SlabBufferMiB:       32,
			SpillToDisk:         true,
			StateDir:            filepath.Join(tmp, "state"),
			OrphanSweeper: config.OrphanSweeperSection{
				Enabled:  false,
				Interval: "1h",
				MaxAge:   "24h",
			},
		},
		Users: []config.UserConfig{
			{
				Username:     "ingest",
				PasswordHash: pwHash,
				HomeDir:      "prod/media",
				ReadOnly:     false,
			},
			{
				Username:     "reader",
				PasswordHash: pwHash,
				HomeDir:      "prod/media",
				ReadOnly:     true,
			},
		},
	}
	if modify != nil {
		modify(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	metrics := telemetry.NewMetrics()
	log := telemetry.NewLogger(io.Discard, "json", "error")
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:            cfg.Multipart.StateDir,
		DefaultPartSize:     cfg.Multipart.DefaultPartSizeMiB << 20,
		UploadConcurrency:   cfg.Multipart.UploadConcurrency,
		DownloadConcurrency: cfg.Multipart.DownloadConcurrency,
		SlabBufferBytes:     cfg.Multipart.SlabBufferMiB << 20,
		SpillToDisk:         cfg.Multipart.SpillToDisk,
		SyncOnCommit:        cfg.Storage.SyncOnCommit,
	}, metrics, log)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := ftp.NewServer(cfg, eng, metrics, log)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start failed: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	return &testServerEnv{
		srv:      srv,
		eng:      eng,
		metrics:  metrics,
		addr:     srv.Addr(),
		rootDir:  cfg.Storage.RootDir,
		stateDir: cfg.Multipart.StateDir,
		cfg:      cfg,
	}
}

type rawFTPConn struct {
	t        *testing.T
	conn     net.Conn
	r        *bufio.Reader
	tlsCache tls.ClientSessionCache
}

func dialRawFTP(t *testing.T, addr string) *rawFTPConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	rc := &rawFTPConn{
		t:        t,
		conn:     c,
		r:        bufio.NewReader(c),
		tlsCache: tls.NewLRUClientSessionCache(16),
	}
	code, _ := rc.readResp()
	if code != 220 {
		t.Fatalf("greeting code = %d, want 220", code)
	}
	return rc
}

func (c *rawFTPConn) readResp() (int, string) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	var lines []string
	var expectPrefix string
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			c.t.Fatalf("readResp err: %v (lines so far: %v)", err, lines)
		}
		line = strings.TrimRight(line, "\r\n")
		lines = append(lines, line)
		if len(line) < 3 {
			continue
		}
		if expectPrefix == "" {
			if len(line) >= 4 && line[3] == '-' {
				expectPrefix = line[:3] + " "
				continue
			}
			code, err := strconv.Atoi(line[:3])
			if err != nil {
				c.t.Fatalf("invalid FTP response %q", line)
			}
			return code, strings.Join(lines, "\n")
		}
		if strings.HasPrefix(line, expectPrefix) {
			code, _ := strconv.Atoi(line[:3])
			return code, strings.Join(lines, "\n")
		}
	}
}

func (c *rawFTPConn) cmd(format string, args ...any) (int, string) {
	c.t.Helper()
	line := fmt.Sprintf(format, args...)
	if _, err := io.WriteString(c.conn, line+"\r\n"); err != nil {
		c.t.Fatalf("write cmd %q: %v", line, err)
	}
	return c.readResp()
}

func (c *rawFTPConn) upgradeTLS() {
	c.t.Helper()
	code, msg := c.cmd("AUTH TLS")
	if code != 234 {
		c.t.Fatalf("AUTH TLS = %d %s", code, msg)
	}
	tc := tls.Client(c.conn, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "127.0.0.1",
		ClientSessionCache: c.tlsCache,
	})
	if err := tc.Handshake(); err != nil {
		c.t.Fatalf("TLS handshake failed: %v", err)
	}
	c.conn = tc
	c.r = bufio.NewReader(tc)
}

func (c *rawFTPConn) loginFTPS(user, pass string) {
	c.t.Helper()
	c.upgradeTLS()
	if code, msg := c.cmd("PBSZ 0"); code != 200 {
		c.t.Fatalf("PBSZ 0 = %d %s", code, msg)
	}
	if code, msg := c.cmd("PROT P"); code != 200 {
		c.t.Fatalf("PROT P = %d %s", code, msg)
	}
	if code, msg := c.cmd("USER %s", user); code != 331 {
		c.t.Fatalf("USER = %d %s", code, msg)
	}
	if code, msg := c.cmd("PASS %s", pass); code != 230 {
		c.t.Fatalf("PASS = %d %s", code, msg)
	}
}

func (c *rawFTPConn) openEPSV(useTLS bool) net.Conn {
	c.t.Helper()
	code, msg := c.cmd("EPSV")
	if code != 229 {
		c.t.Fatalf("EPSV = %d %s", code, msg)
	}
	start := strings.Index(msg, "(|||")
	end := strings.Index(msg, "|)")
	if start < 0 || end < 0 {
		c.t.Fatalf("malformed EPSV response %q", msg)
	}
	port := msg[start+4 : end]
	dc, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 3*time.Second)
	if err != nil {
		c.t.Fatalf("dial EPSV %s: %v", port, err)
	}
	if !useTLS {
		return dc
	}
	return tls.Client(dc, &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "127.0.0.1",
		ClientSessionCache: c.tlsCache,
	})
}

func TestServerFTPSHandshakeAndAuthRules(t *testing.T) {
	env := startTestFTPServer(t, nil)

	// Plaintext PASS before AUTH TLS must return 530
	c1 := dialRawFTP(t, env.addr)
	code, _ := c1.cmd("USER ingest")
	if code != 331 && code != 530 {
		t.Fatalf("plaintext USER = %d, want 331 or 530", code)
	}
	if code == 331 {
		code, _ = c1.cmd("PASS secret123")
		if code != 530 {
			t.Fatalf("plaintext PASS = %d, want 530", code)
		}
	}

	// AUTH TLS + wrong password -> 530
	c2 := dialRawFTP(t, env.addr)
	c2.upgradeTLS()
	_, _ = c2.cmd("USER ingest")
	if code, _ := c2.cmd("PASS wrong"); code != 530 {
		t.Fatalf("wrong PASS = %d, want 530", code)
	}

	// AUTH TLS + valid login, but PROT C rejected with 521 on EPSV/LIST when allow_plaintext_auth=false
	c3 := dialRawFTP(t, env.addr)
	c3.upgradeTLS()
	_, _ = c3.cmd("USER ingest")
	if code, msg := c3.cmd("PASS secret123"); code != 230 {
		t.Fatalf("valid FTPS PASS = %d %s", code, msg)
	}
	_, _ = c3.cmd("PBSZ 0")
	_, _ = c3.cmd("PROT C")
	if code, _ := c3.cmd("EPSV"); code != 521 {
		t.Fatalf("EPSV under PROT C = %d, want 521", code)
	}
}

func TestServerReadOnlyAndConnectionLimits(t *testing.T) {
	env := startTestFTPServer(t, func(c *config.ServerConfig) {
		c.Server.MaxConnectionsPerIP = 2
		c.Server.Passive.PortMin = 51150
		c.Server.Passive.PortMax = 51180
	})

	c1 := dialRawFTP(t, env.addr)
	c1.loginFTPS("reader", "secret123")

	for _, writeCmd := range []string{
		"MKD /newdir",
		"STOR /blocked.bin",
		"DELE /blocked.bin",
		"RMD /newdir",
		"SITE MPINIT 5242880 100 /blocked.bin",
		"SITE MPABORT /blocked.bin",
	} {
		code, msg := c1.cmd("%s", writeCmd)
		if code != 550 {
			t.Fatalf("read_only %q = %d (%s), want 550", writeCmd, code, msg)
		}
	}

	c2 := dialRawFTP(t, env.addr)
	_ = c2

	// 3rd connection from same IP must receive 421
	raw3, err := net.DialTimeout("tcp", env.addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw3.Close()
	line, err := bufio.NewReader(raw3).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "421") {
		t.Fatalf("3rd connection greeting = %q (err=%v), want 421", line, err)
	}
}

func TestServerStandardWorkflowAndPassiveRange(t *testing.T) {
	env := startTestFTPServer(t, func(c *config.ServerConfig) {
		c.Server.Passive.NATPublicIP = "203.0.113.55"
		c.Server.Passive.PortMin = 51200
		c.Server.Passive.PortMax = 51220
	})

	c := dialRawFTP(t, env.addr)
	c.loginFTPS("ingest", "secret123")

	if code, msg := c.cmd("FEAT"); code != 211 || !strings.Contains(msg, "X-MP") {
		t.Fatalf("FEAT = %d %s", code, msg)
	}
	if code, msg := c.cmd("PWD"); code != 257 || !strings.Contains(msg, `"/"`) {
		t.Fatalf("PWD = %d %s", code, msg)
	}
	if code, _ := c.cmd("MKD /clips"); code != 257 {
		t.Fatalf("MKD = %d", code)
	}
	if code, _ := c.cmd("CWD /clips"); code != 250 {
		t.Fatalf("CWD = %d", code)
	}

	// Verify PASV advertises nat_public_ip and a port in [51200, 51220]
	code, pasvMsg := c.cmd("PASV")
	if code != 227 || !strings.Contains(pasvMsg, "(203,0,113,55,") {
		t.Fatalf("PASV = %d %s, expected NAT IP 203,0,113,55", code, pasvMsg)
	}
	openIdx := strings.Index(pasvMsg, "(")
	closeIdx := strings.Index(pasvMsg, ")")
	nums := strings.Split(pasvMsg[openIdx+1:closeIdx], ",")
	p1, _ := strconv.Atoi(nums[4])
	p2, _ := strconv.Atoi(nums[5])
	pasvPort := p1*256 + p2
	if pasvPort < 51200 || pasvPort > 51220 {
		t.Fatalf("PASV port %d outside 51200..51220", pasvPort)
	}

	// Upload file via EPSV + STOR
	payload := []byte("hello standard ftps world 0123456789")
	dc := c.openEPSV(true)
	if _, err := io.WriteString(c.conn, "STOR sample.txt\r\n"); err != nil {
		t.Fatal(err)
	}
	if code150, _ := c.readResp(); code150 != 150 {
		t.Fatalf("STOR 150 = %d", code150)
	}
	if _, err := dc.Write(payload); err != nil {
		t.Fatal(err)
	}
	_ = dc.Close()
	if code226, msg := c.readResp(); code226 != 226 {
		t.Fatalf("STOR 226 = %d %s", code226, msg)
	}

	if code, msg := c.cmd("SIZE sample.txt"); code != 213 || !strings.HasSuffix(msg, strconv.Itoa(len(payload))) {
		t.Fatalf("SIZE = %d %s", code, msg)
	}
	if code, _ := c.cmd("MDTM sample.txt"); code != 213 {
		t.Fatalf("MDTM = %d", code)
	}

	// REST 6 + RETR
	if code, _ := c.cmd("REST 6"); code != 350 {
		t.Fatalf("REST = %d", code)
	}
	dcRetr := c.openEPSV(true)
	_, _ = io.WriteString(c.conn, "RETR sample.txt\r\n")
	if code150, _ := c.readResp(); code150 != 150 {
		t.Fatalf("RETR 150 = %d", code150)
	}
	got, err := io.ReadAll(dcRetr)
	_ = dcRetr.Close()
	if err != nil || !bytes.Equal(got, payload[6:]) {
		t.Fatalf("RETR got=%q err=%v, want %q", string(got), err, string(payload[6:]))
	}
	if code226, _ := c.readResp(); code226 != 226 {
		t.Fatalf("RETR 226 = %d", code226)
	}

	// LIST and NLST
	dcList := c.openEPSV(true)
	_, _ = io.WriteString(c.conn, "NLST\r\n")
	_, _ = c.readResp()
	nlstOut, _ := io.ReadAll(dcList)
	_ = dcList.Close()
	_, _ = c.readResp()
	if !strings.Contains(string(nlstOut), "sample.txt") {
		t.Fatalf("NLST missing sample.txt: %q", string(nlstOut))
	}

	if code, _ := c.cmd("DELE sample.txt"); code != 250 {
		t.Fatalf("DELE = %d", code)
	}
	if code, _ := c.cmd("CDUP"); code != 250 && code != 200 {
		t.Fatalf("CDUP = %d", code)
	}
	if code, _ := c.cmd("RMD /clips"); code != 250 {
		t.Fatalf("RMD = %d", code)
	}
	if code, _ := c.cmd("QUIT"); code != 221 {
		t.Fatalf("QUIT = %d", code)
	}
}

func TestServerXMPPathsWithSpaces(t *testing.T) {
	env := startTestFTPServer(t, func(c *config.ServerConfig) {
		c.Server.Passive.PortMin = 51230
		c.Server.Passive.PortMax = 51260
	})

	c := dialRawFTP(t, env.addr)
	c.loginFTPS("ingest", "secret123")

	data := []byte("twelve-bytes")
	sum := sha256.Sum256(data)
	hexDigest := hex.EncodeToString(sum[:])

	remotePath := "/folder with spaces/Final Cut 01.mov"
	code, msg := c.cmd("SITE MPINIT %d %d %s", manifest.MinPartSize, len(data), remotePath)
	if code != 200 {
		t.Fatalf("SITE MPINIT = %d %s", code, msg)
	}
	var uploadID string
	for tok := range strings.FieldsSeq(msg) {
		if after, ok := strings.CutPrefix(tok, "upload_id="); ok {
			uploadID = after
		}
	}
	if uploadID == "" {
		t.Fatalf("missing upload_id in %q", msg)
	}

	if code, msg := c.cmd("SITE MPPART %s 1 %d %s", uploadID, len(data), hexDigest); code != 200 {
		t.Fatalf("SITE MPPART = %d %s", code, msg)
	}
	dc := c.openEPSV(true)
	_, _ = io.WriteString(c.conn, "STOR "+remotePath+"\r\n")
	if c150, m150 := c.readResp(); c150 != 150 {
		t.Fatalf("MPPART STOR 150 = %d %s", c150, m150)
	}
	_, _ = dc.Write(data)
	_ = dc.Close()
	if c226, m226 := c.readResp(); c226 != 226 {
		t.Fatalf("MPPART STOR 226 = %d %s", c226, m226)
	}

	code, statusMsg := c.cmd("SITE MPSTATUS %s", remotePath)
	if code != 200 {
		t.Fatalf("SITE MPSTATUS = %d %s", code, statusMsg)
	}
	jsonIdx := strings.Index(statusMsg, "{")
	if jsonIdx < 0 {
		t.Fatalf("missing JSON in MPSTATUS %q", statusMsg)
	}
	var rep manifest.StatusReport
	if err := json.Unmarshal([]byte(statusMsg[jsonIdx:]), &rep); err != nil {
		t.Fatalf("unmarshal MPSTATUS: %v", err)
	}
	if rep.UploadID != uploadID || rep.ContiguousOffset != int64(len(data)) {
		t.Fatalf("unexpected MPSTATUS report: %+v", rep)
	}

	if code, msg := c.cmd("SITE MPCOMPLETE %s", uploadID); code != 200 {
		t.Fatalf("SITE MPCOMPLETE = %d %s", code, msg)
	}
	if code, msg := c.cmd("SIZE %s", remotePath); code != 213 || !strings.HasSuffix(msg, "12") {
		t.Fatalf("SIZE spaces path = %d %s, want 213 12", code, msg)
	}
}

func TestServerConcurrentABORWithTelnetPrefix(t *testing.T) {
	env := startTestFTPServer(t, func(c *config.ServerConfig) {
		c.Server.Passive.PortMin = 51270
		c.Server.Passive.PortMax = 51299
	})

	c := dialRawFTP(t, env.addr)
	c.loginFTPS("ingest", "secret123")

	dc := c.openEPSV(true)
	defer dc.Close()

	_, _ = io.WriteString(c.conn, "STOR /inflight-abort.bin\r\n")
	if c150, _ := c.readResp(); c150 != 150 {
		t.Fatalf("STOR 150 = %d", c150)
	}

	// Write 6 MiB so at least one 5 MiB slab is staged, keeping data socket open!
	chunk := make([]byte, 6<<20)
	if _, err := dc.Write(chunk); err != nil {
		t.Fatalf("data write failed: %v", err)
	}

	// Send telnet IP/Synch urgent prefix + ABOR while STOR is still waiting for more data
	if _, err := c.conn.Write([]byte{0xff, 0xf4, 0xff, 0xf2, 'A', 'B', 'O', 'R', '\r', '\n'}); err != nil {
		t.Fatalf("write ABOR failed: %v", err)
	}

	code1, msg1 := c.readResp()
	if code1 == 426 {
		code2, msg2 := c.readResp()
		if code2 != 226 {
			t.Fatalf("post-426 ABOR reply = %d %s, want 226", code2, msg2)
		}
	} else if code1 != 226 {
		t.Fatalf("ABOR reply = %d %s, want 426/226", code1, msg1)
	}

	if env.eng.ActiveUploadsCount() != 0 {
		t.Fatalf("ActiveUploadsCount = %d after ABOR, want 0", env.eng.ActiveUploadsCount())
	}
	entries, _ := os.ReadDir(env.stateDir)
	if len(entries) != 0 {
		t.Fatalf("expected 0 staged dirs after ABOR, got %d", len(entries))
	}
	if env.metrics.Snapshot().MultipartAborts < 1 {
		t.Fatalf("MultipartAborts = %d, want >= 1", env.metrics.Snapshot().MultipartAborts)
	}

	// Ensure control channel still works cleanly on subsequent commands over TLS
	if code, _ := c.cmd("NOOP"); code != 200 {
		t.Fatalf("NOOP after ABOR = %d, want 200", code)
	}
}

func TestServerABORAfterTelnetBlankLineAndUTF8F2Filename(t *testing.T) {
	pwF2, err := auth.HashPassword("sec\xf2ret!", 4096, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	env := startTestFTPServer(t, func(c *config.ServerConfig) {
		c.Server.Passive.PortMin = 51700
		c.Server.Passive.PortMax = 51729
		c.Users = append(c.Users, config.UserConfig{
			Username:     "f2user",
			PasswordHash: pwF2,
			HomeDir:      "prod/media",
		})
	})

	// 1. Argument containing byte 0xF2 must NOT have 0xF2 stripped by stripTelnetIAC
	cf2 := dialRawFTP(t, env.addr)
	cf2.loginFTPS("f2user", "sec\xf2ret!")
	_ = cf2.conn.Close()

	// 2. Partial command bytes ("NO") arriving mid-transfer must survive SetReadDeadline and pair with "OP\r\n"
	c := dialRawFTP(t, env.addr)
	c.loginFTPS("ingest", "secret123")
	dc1 := c.openEPSV(true)
	_, _ = io.WriteString(c.conn, "STOR /partial-cmd-test.bin\r\n")
	if c150, _ := c.readResp(); c150 != 150 {
		t.Fatalf("STOR 150 = %d", c150)
	}
	_, _ = dc1.Write([]byte("payload-ok"))
	// Send first half of "NOOP\r\n" BEFORE data transfer closes
	_, _ = c.conn.Write([]byte("NO"))
	time.Sleep(25 * time.Millisecond)
	_ = dc1.Close()
	if c226, _ := c.readResp(); c226 != 226 {
		t.Fatalf("STOR 226 = %d", c226)
	}
	// Now send remaining "OP\r\n" and verify framing remained intact -> 200
	_, _ = c.conn.Write([]byte("OP\r\n"))
	if c200, msg := c.readResp(); c200 != 200 {
		t.Fatalf("split NO+OP across transfer deadline = %d %s, want 200", c200, msg)
	}

	// 3. Telnet-only urgent line (\xff\xf4\xff\xf2\r\n) followed by ABOR\r\n on next line during STOR
	dc2 := c.openEPSV(true)
	defer dc2.Close()
	_, _ = io.WriteString(c.conn, "STOR /two-line-abor.bin\r\n")
	if c150, _ := c.readResp(); c150 != 150 {
		t.Fatalf("STOR 150 = %d", c150)
	}
	_, _ = dc2.Write([]byte("partial-bytes"))
	_, _ = c.conn.Write([]byte{0xff, 0xf4, 0xff, 0xf2, '\r', '\n'})
	time.Sleep(30 * time.Millisecond)
	_, _ = c.conn.Write([]byte("ABOR\r\n"))

	code1, _ := c.readResp()
	if code1 == 426 {
		if code2, _ := c.readResp(); code2 != 226 {
			t.Fatalf("expected 226 after 426, got %d", code2)
		}
	} else if code1 != 226 {
		t.Fatalf("expected 426/226 on two-line ABOR, got %d", code1)
	}
	if code, _ := c.cmd("NOOP"); code != 200 {
		t.Fatalf("NOOP after two-line ABOR = %d", code)
	}
}

func TestServerOversizedControlLineAndRMDSafetyAndMPPARTUpfront(t *testing.T) {
	env := startTestFTPServer(t, func(c *config.ServerConfig) {
		c.Server.Passive.PortMin = 51730
		c.Server.Passive.PortMax = 51759
	})

	// 1. Oversized control line (> 16 KiB without newline) rejected with 500
	cBig := dialRawFTP(t, env.addr)
	bigLine := "NOOP " + strings.Repeat("A", 20000) + "\r\n"
	_, _ = io.WriteString(cBig.conn, bigLine)
	codeBig, _ := cBig.readResp()
	if codeBig != 500 {
		t.Fatalf("oversized line code = %d, want 500", codeBig)
	}

	// 2. RMD on regular file must return 550 and NOT delete the file
	c := dialRawFTP(t, env.addr)
	c.loginFTPS("ingest", "secret123")
	dc := c.openEPSV(true)
	_, _ = io.WriteString(c.conn, "STOR /keep-file.txt\r\n")
	_, _ = c.readResp()
	_, _ = dc.Write([]byte("important"))
	_ = dc.Close()
	_, _ = c.readResp()

	if code, _ := c.cmd("RMD /keep-file.txt"); code != 550 {
		t.Fatalf("RMD on regular file = %d, want 550", code)
	}
	if code, msg := c.cmd("SIZE /keep-file.txt"); code != 213 || !strings.HasSuffix(msg, "9") {
		t.Fatalf("regular file deleted by RMD! SIZE = %d %s", code, msg)
	}

	// 3. SITE MPPART with invalid upload_id fails upfront (not 200) and never leaks stateDir/rootDir
	codeMP, msgMP := c.cmd("SITE MPPART mp-doesnotexist 1 5242880 %s", strings.Repeat("a", 64))
	if codeMP == 200 {
		t.Fatalf("SITE MPPART with unknown upload_id returned 200; want upfront 450/550")
	}
	if strings.Contains(msgMP, env.rootDir) || strings.Contains(msgMP, env.stateDir) {
		t.Fatalf("error reply leaked server filesystem path: %q", msgMP)
	}
}

func TestServerShutdownRaceAndTLSReloadAndPORT(t *testing.T) {
	// 1. Start plaintext server with no cert, reload with TLS cert enabled, verify AUTH TLS works
	tmp := t.TempDir()
	pwHash, _ := auth.HashPassword("secret123", 4096, 1, 1)
	cfgPlain := &config.ServerConfig{
		Server: config.ServerSection{
			ListenAddr:          "127.0.0.1:0",
			AllowPlaintextAuth:  true,
			IdleTimeout:         "5m",
			MaxConnections:      32,
			MaxConnectionsPerIP: 32,
			Extensions:          config.ExtensionsSection{MultipartAdvertise: true},
			TLS:                 config.TLSSection{MinVersion: "1.2"},
			Passive:             config.PassiveSection{PortMin: 51760, PortMax: 51779},
		},
		Storage: config.StorageSection{RootDir: filepath.Join(tmp, "data")},
		Multipart: config.MultipartSection{
			DefaultPartSizeMiB: 5,
			StateDir:           filepath.Join(tmp, "state"),
			OrphanSweeper:      config.OrphanSweeperSection{Interval: "1h", MaxAge: "24h"},
		},
		Users: []config.UserConfig{
			{Username: "u1", PasswordHash: pwHash, HomeDir: "ns/p", MaxUploadBPS: 80000},
		},
	}
	if err := cfgPlain.Validate(); err != nil {
		t.Fatal(err)
	}
	m := telemetry.NewMetrics()
	log := telemetry.NewLogger(io.Discard, "json", "error")
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:        cfgPlain.Multipart.StateDir,
		DefaultPartSize: manifest.MinPartSize,
	}, m, log)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := ftp.NewServer(cfgPlain, eng, m, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}

	// Plaintext active PORT + FXP rejection + rate limit check
	cp := dialRawFTP(t, srv.Addr())
	_, _ = cp.cmd("USER u1")
	if code, _ := cp.cmd("PASS secret123"); code != 230 {
		t.Fatalf("plaintext PASS = %d, want 230", code)
	}
	if code, _ := cp.cmd("PORT 198,51,100,9,40,1"); code != 504 {
		t.Fatalf("cross-IP FXP PORT = %d, want 504", code)
	}
	portLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer portLn.Close()
	pNum := portLn.Addr().(*net.TCPAddr).Port
	if code, msg := cp.cmd("PORT 127,0,0,1,%d,%d", pNum/256, pNum%256); code != 200 {
		t.Fatalf("PORT = %d %s", code, msg)
	}
	t0 := time.Now()
	_, _ = io.WriteString(cp.conn, "STOR /port-limited.bin\r\n")
	if c150, _ := cp.readResp(); c150 != 150 {
		t.Fatalf("PORT STOR 150 = %d", c150)
	}
	activeConn, err := portLn.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = activeConn.Write(bytes.Repeat([]byte("R"), 100_000)) // capped at 80,000 B/s
	_ = activeConn.Close()
	if c226, _ := cp.readResp(); c226 != 226 {
		t.Fatalf("PORT STOR 226 = %d", c226)
	}
	if time.Since(t0) < 400*time.Millisecond {
		t.Fatalf("expected server max_upload_bps rate limit to throttle PORT upload, took %v", time.Since(t0))
	}

	// Reload enabling TLS 1.3 dynamically
	certFile, keyFile := generateTestCert(t, tmp)
	cfgTLS := *cfgPlain
	cfgTLS.Server.TLS.CertFile = certFile
	cfgTLS.Server.TLS.KeyFile = keyFile
	cfgTLS.Server.TLS.MinVersion = "1.3"
	if err := cfgTLS.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := srv.Reload(&cfgTLS); err != nil {
		t.Fatalf("Reload enabling TLS failed: %v", err)
	}

	ct := dialRawFTP(t, srv.Addr())
	ct.upgradeTLS() // must succeed now!
	_, _ = ct.cmd("PBSZ 0")
	_, _ = ct.cmd("PROT P")
	_, _ = ct.cmd("USER u1")
	_, _ = ct.cmd("PASS secret123")
	_, _ = ct.cmd("EPSV")

	// Shutdown with immediate expired context to exercise forceClose() concurrently under -race
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}
