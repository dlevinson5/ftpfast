package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ftpfast/internal/config"
)

func TestLoadServerConfigSpecExample(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ftpfastd.yaml")
	yamlData := `
# Server configuration comment
server:
  listen_addr: "0.0.0.0:2121"
  allow_plaintext_auth: false
  idle_timeout: "10m"
  max_connections: 512
  max_connections_per_ip: 32
  extensions:
    multipart_advertise: true
  tls:
    min_version: "1.2"
    cert_file: "/etc/ftpfast/tls/server.crt"
    key_file: "/etc/ftpfast/tls/server.key"
  passive:
    nat_public_ip: "203.0.113.10"
    port_min: 50000
    port_max: 50499

storage:
  root_dir: "/var/lib/ftpfast/data"

multipart:
  default_part_size_mib: 16
  upload_concurrency: 16
  download_concurrency: 16
  slab_buffer_mib: 512
  spill_to_disk: true
  state_dir: "/var/lib/ftpfast/manifests"
  orphan_sweeper:
    enabled: true
    interval: "1h"
    max_age: "24h"
    dry_run: false

users:
  - username: "media-ingest"
    password_hash: "$argon2id$v=19$m=65536,t=3,p=4$salt#notacomment$hash"
    home_dir: "prod-media/ingest/media-ingest"
    read_only: false
    max_upload_bps: 104857600
    max_download_bps: 209715200
  - username: "auditor"
    password_hash: '$argon2id$v=19$m=65536,t=3,p=4$salt2$hash2'
    home_dir: "prod-media/ingest"
    read_only: true
    max_upload_bps: 0
    max_download_bps: 0

telemetry:
  health_listen_addr: "127.0.0.1:9121" # inline comment
  log_format: "json"
  log_level: "info"
`
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadServerConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadServerConfig failed: %v", err)
	}

	if cfg.Server.ListenAddr != "0.0.0.0:2121" {
		t.Fatalf("ListenAddr = %q, want 0.0.0.0:2121", cfg.Server.ListenAddr)
	}
	if cfg.Server.AllowPlaintextAuth {
		t.Fatalf("AllowPlaintextAuth = true, want false")
	}
	if cfg.IdleTimeoutDur != 10*time.Minute {
		t.Fatalf("IdleTimeoutDur = %v, want 10m", cfg.IdleTimeoutDur)
	}
	if cfg.Server.MaxConnections != 512 || cfg.Server.MaxConnectionsPerIP != 32 {
		t.Fatalf("connection limits = (%d, %d), want (512, 32)", cfg.Server.MaxConnections, cfg.Server.MaxConnectionsPerIP)
	}
	if !cfg.Server.Extensions.MultipartAdvertise {
		t.Fatalf("MultipartAdvertise = false, want true")
	}
	if cfg.Server.Passive.NATPublicIP != "203.0.113.10" || cfg.Server.Passive.PortMin != 50000 || cfg.Server.Passive.PortMax != 50499 {
		t.Fatalf("Passive = %+v", cfg.Server.Passive)
	}
	if cfg.Storage.RootDir != "/var/lib/ftpfast/data" || !cfg.Storage.SyncOnCommit {
		t.Fatalf("Storage = %+v, want RootDir=/var/lib/ftpfast/data SyncOnCommit=true", cfg.Storage)
	}
	if cfg.Multipart.DefaultPartSizeMiB != 16 || cfg.Multipart.SlabBufferMiB != 512 || !cfg.Multipart.SpillToDisk {
		t.Fatalf("Multipart = %+v", cfg.Multipart)
	}
	if cfg.SweepIntervalDur != time.Hour || cfg.SweepMaxAgeDur != 24*time.Hour {
		t.Fatalf("sweeper durations = (%v, %v), want (1h, 24h)", cfg.SweepIntervalDur, cfg.SweepMaxAgeDur)
	}
	if len(cfg.Users) != 2 {
		t.Fatalf("len(Users) = %d, want 2", len(cfg.Users))
	}
	if cfg.Users[0].PasswordHash != "$argon2id$v=19$m=65536,t=3,p=4$salt#notacomment$hash" {
		t.Fatalf("Users[0].PasswordHash = %q (# inside double quotes should be preserved)", cfg.Users[0].PasswordHash)
	}
	if cfg.Users[0].MaxUploadBPS != 104857600 || cfg.Users[0].MaxDownloadBPS != 209715200 {
		t.Fatalf("Users[0] rate limits = (%d, %d)", cfg.Users[0].MaxUploadBPS, cfg.Users[0].MaxDownloadBPS)
	}
	if !cfg.Users[1].ReadOnly {
		t.Fatalf("Users[1].ReadOnly = false, want true")
	}
	if cfg.Telemetry.HealthListenAddr != "127.0.0.1:9121" || cfg.Telemetry.LogFormat != "json" {
		t.Fatalf("Telemetry = %+v", cfg.Telemetry)
	}
}

func TestLoadServerConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantSub string
	}{
		{
			name: "port_min greater than port_max",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
  passive:
    port_min: 50500
    port_max: 50000
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
`,
			wantSub: "passive",
		},
		{
			name: "invalid tls min_version",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
  tls:
    min_version: "1.0"
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
`,
			wantSub: "min_version",
		},
		{
			name: "missing storage root_dir",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
multipart:
  state_dir: "/tmp/state"
`,
			wantSub: "root_dir",
		},
		{
			name: "malformed yaml line",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
   bad_indent_without_parent
`,
			wantSub: "line",
		},
	}

	dir := t.TempDir()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "bad-"+string(rune('a'+i))+".yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := config.LoadServerConfig(p)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
				t.Fatalf("error %q did not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestDefaultClientConfig(t *testing.T) {
	def := config.DefaultClientConfig()
	if def.Connection.Port != 2121 || def.Transfer.PartSizeMiB != 16 || def.Transfer.UploadConcurrency != 16 || !def.Transfer.UseXMPExtensions {
		t.Fatalf("DefaultClientConfig = %+v", def)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := config.ExpandPath("~/x"); got != filepath.Join(home, "x") {
		t.Fatalf("ExpandPath = %q", got)
	}
}

func TestConfigStrictScalarTypes(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "quoted read_only string must not fail open to false",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
users:
  - username: "auditor"
    password_hash: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHQ$dGFndGFn"
    home_dir: "prod/ro"
    read_only: "true"
`,
		},
		{
			name: "legacy namespace and prefix must error",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
users:
  - username: "old"
    password_hash: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHQ$dGFndGFn"
    namespace: "prod"
    prefix: "old"
`,
		},
		{
			name: "missing home_dir must error",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
users:
  - username: "nohome"
    password_hash: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHQ$dGFndGFn"
`,
		},
		{
			name: "invalid integer rate limit string must error",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
users:
  - username: "u1"
    password_hash: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHQ$dGFndGFn"
    home_dir: "prod/u1"
    max_upload_bps: "100mb"
`,
		},
		{
			name: "duplicate usernames must error",
			yaml: `
server:
  listen_addr: "127.0.0.1:2121"
  allow_plaintext_auth: true
storage:
  root_dir: "/tmp/data"
multipart:
  state_dir: "/tmp/state"
users:
  - username: "dup"
    password_hash: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHQ$dGFndGFn"
    home_dir: "prod/a"
  - username: "dup"
    password_hash: "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHQ$dGFndGFn"
    home_dir: "prod/b"
`,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "strict-"+string(rune('a'+i))+".yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := config.LoadServerConfig(p); err == nil {
				t.Fatalf("expected LoadServerConfig error for %s, got nil", tc.name)
			}
		})
	}
}

func TestClientDefaultsUseTempDirForState(t *testing.T) {
	cfg := config.DefaultClientConfig()
	if !strings.HasPrefix(cfg.State.ManifestDir, os.TempDir()) || !strings.HasPrefix(cfg.State.DBPath, os.TempDir()) {
		t.Fatalf("state defaults not under temp dir: %+v", cfg.State)
	}

}
