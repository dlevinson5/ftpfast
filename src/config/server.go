package config

import (
	"crypto/tls"
	"fmt"
	"os"
	"strings"
	"time"
)

type ServerConfig struct {
	Server           ServerSection    `json:"server"`
	Storage          StorageSection   `json:"storage"`
	Multipart        MultipartSection `json:"multipart"`
	Users            []UserConfig     `json:"users"`
	Telemetry        TelemetrySection `json:"telemetry"`
	IdleTimeoutDur   time.Duration    `json:"-"`
	SweepIntervalDur time.Duration    `json:"-"`
	SweepMaxAgeDur   time.Duration    `json:"-"`
	TLSMinVersionVal uint16           `json:"-"`
}

type ServerSection struct {
	ListenAddr          string            `json:"listen_addr"`
	AllowPlaintextAuth  bool              `json:"allow_plaintext_auth"`
	IdleTimeout         string            `json:"idle_timeout"`
	MaxConnections      int               `json:"max_connections"`
	MaxConnectionsPerIP int               `json:"max_connections_per_ip"`
	Extensions          ExtensionsSection `json:"extensions"`
	TLS                 TLSSection        `json:"tls"`
	Passive             PassiveSection    `json:"passive"`
}

type ExtensionsSection struct {
	MultipartAdvertise bool `json:"multipart_advertise"`
}

type TLSSection struct {
	MinVersion string `json:"min_version"`
	CertFile   string `json:"cert_file"`
	KeyFile    string `json:"key_file"`
}

type PassiveSection struct {
	NATPublicIP string `json:"nat_public_ip"`
	PortMin     int    `json:"port_min"`
	PortMax     int    `json:"port_max"`
}

type StorageSection struct {
	RootDir      string `json:"root_dir"`
	SyncOnCommit bool   `json:"sync_on_commit"`
}

type MultipartSection struct {
	DefaultPartSizeMiB  int64                `json:"default_part_size_mib"`
	UploadConcurrency   int                  `json:"upload_concurrency"`
	DownloadConcurrency int                  `json:"download_concurrency"`
	SlabBufferMiB       int64                `json:"slab_buffer_mib"`
	SpillToDisk         bool                 `json:"spill_to_disk"`
	StateDir            string               `json:"state_dir"`
	OrphanSweeper       OrphanSweeperSection `json:"orphan_sweeper"`
}

type OrphanSweeperSection struct {
	Enabled  bool   `json:"enabled"`
	Interval string `json:"interval"`
	MaxAge   string `json:"max_age"`
	DryRun   bool   `json:"dry_run"`
}

type UserConfig struct {
	Username       string `json:"username"`
	PasswordHash   string `json:"password_hash"`
	HomeDir        string `json:"home_dir"`
	ReadOnly       bool   `json:"read_only"`
	MaxUploadBPS   int64  `json:"max_upload_bps"`
	MaxDownloadBPS int64  `json:"max_download_bps"`
}

type TelemetrySection struct {
	HealthListenAddr string `json:"health_listen_addr"`
	LogFormat        string `json:"log_format"`
	LogLevel         string `json:"log_level"`
}

// ParseTLSMinVersion converts "1.2" or "1.3" into crypto/tls version constants.
func ParseTLSMinVersion(v string) (uint16, error) {
	switch v {
	case "", "1.2":
		return tls.VersionTLS12, nil
	case "1.3":
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("unsupported tls min_version %q (must be \"1.2\" or \"1.3\")", v)
	}
}

// LoadServerConfig reads, parses, expands paths, applies defaults, and validates ftpfastsrv.yaml.
func LoadServerConfig(path string) (*ServerConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read server config: %w", err)
	}
	doc, err := ParseYAML(raw)
	if err != nil {
		return nil, err
	}

	srv := getMap(doc, "server")
	ext := getMap(srv, "extensions")
	tlsMap := getMap(srv, "tls")
	pasv := getMap(srv, "passive")
	stor := getMap(doc, "storage")
	mp := getMap(doc, "multipart")
	sweep := getMap(mp, "orphan_sweeper")
	tele := getMap(doc, "telemetry")

	var yc yamlCollector
	cfg := &ServerConfig{
		Server: ServerSection{
			ListenAddr:          getString(srv, "listen_addr", "0.0.0.0:2121"),
			AllowPlaintextAuth:  yc.boolVal(srv, "allow_plaintext_auth", false),
			IdleTimeout:         getString(srv, "idle_timeout", "10m"),
			MaxConnections:      yc.intVal(srv, "max_connections", 512),
			MaxConnectionsPerIP: yc.intVal(srv, "max_connections_per_ip", 32),
			Extensions: ExtensionsSection{
				MultipartAdvertise: yc.boolVal(ext, "multipart_advertise", true),
			},
			TLS: TLSSection{
				MinVersion: getString(tlsMap, "min_version", "1.2"),
				CertFile:   getString(tlsMap, "cert_file", ""),
				KeyFile:    getString(tlsMap, "key_file", ""),
			},
			Passive: PassiveSection{
				NATPublicIP: getString(pasv, "nat_public_ip", ""),
				PortMin:     yc.intVal(pasv, "port_min", 50000),
				PortMax:     yc.intVal(pasv, "port_max", 50499),
			},
		},
		Storage: StorageSection{
			RootDir:      getString(stor, "root_dir", ""),
			SyncOnCommit: yc.boolVal(stor, "sync_on_commit", true),
		},
		Multipart: MultipartSection{
			DefaultPartSizeMiB:  clampPartSizeMiB(yc.int64Val(mp, "default_part_size_mib", 16)),
			UploadConcurrency:   yc.intVal(mp, "upload_concurrency", 16),
			DownloadConcurrency: yc.intVal(mp, "download_concurrency", 16),
			SlabBufferMiB:       yc.int64Val(mp, "slab_buffer_mib", 512),
			SpillToDisk:         yc.boolVal(mp, "spill_to_disk", true),
			StateDir:            getString(mp, "state_dir", "/var/lib/ftpfast/manifests"),
			OrphanSweeper: OrphanSweeperSection{
				Enabled:  yc.boolVal(sweep, "enabled", true),
				Interval: getString(sweep, "interval", "1h"),
				MaxAge:   getString(sweep, "max_age", "24h"),
				DryRun:   yc.boolVal(sweep, "dry_run", false),
			},
		},
		Telemetry: TelemetrySection{
			HealthListenAddr: getString(tele, "health_listen_addr", "127.0.0.1:9121"),
			LogFormat:        getString(tele, "log_format", "json"),
			LogLevel:         getString(tele, "log_level", "info"),
		},
	}

	if usersSeq, ok := doc["users"].([]any); ok {
		for i, item := range usersSeq {
			um, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("users[%d]: expected mapping", i)
			}
			if _, old := um["namespace"]; old {
				return nil, fmt.Errorf("users[%d]: namespace/prefix are no longer supported; use home_dir", i)
			}
			if _, old := um["prefix"]; old {
				return nil, fmt.Errorf("users[%d]: namespace/prefix are no longer supported; use home_dir", i)
			}
			u := UserConfig{
				Username:       getString(um, "username", ""),
				PasswordHash:   getString(um, "password_hash", ""),
				HomeDir:        getString(um, "home_dir", ""),
				ReadOnly:       yc.boolVal(um, "read_only", false),
				MaxUploadBPS:   yc.int64Val(um, "max_upload_bps", 0),
				MaxDownloadBPS: yc.int64Val(um, "max_download_bps", 0),
			}
			if yc.err != nil {
				return nil, fmt.Errorf("users[%d]: %w", i, yc.err)
			}
			if u.Username == "" {
				return nil, fmt.Errorf("users[%d]: username is required", i)
			}
			if strings.TrimSpace(u.HomeDir) == "" {
				return nil, fmt.Errorf("users[%d]: home_dir is required", i)
			}
			cfg.Users = append(cfg.Users, u)
		}
	}
	if yc.err != nil {
		return nil, yc.err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate normalizes paths, parses durations/TLS versions, and validates invariants.
func (c *ServerConfig) Validate() error {
	var err error
	if c.Storage.RootDir, err = ExpandPath(c.Storage.RootDir); err != nil {
		return err
	}
	if c.Storage.RootDir == "" {
		return fmt.Errorf("storage.root_dir is required")
	}
	if c.Multipart.StateDir, err = ExpandPath(c.Multipart.StateDir); err != nil {
		return err
	}
	if c.Multipart.StateDir == "" {
		return fmt.Errorf("multipart.state_dir is required")
	}
	if c.Server.TLS.CertFile, err = ExpandPath(c.Server.TLS.CertFile); err != nil {
		return err
	}
	if c.Server.TLS.KeyFile, err = ExpandPath(c.Server.TLS.KeyFile); err != nil {
		return err
	}

	c.TLSMinVersionVal, err = ParseTLSMinVersion(c.Server.TLS.MinVersion)
	if err != nil {
		return err
	}

	if c.Server.MaxConnections < 0 || c.Server.MaxConnectionsPerIP < 0 {
		return fmt.Errorf("server connection limits cannot be negative")
	}
	if c.Server.Passive.PortMin < 1 || c.Server.Passive.PortMax > 65535 || c.Server.Passive.PortMin > c.Server.Passive.PortMax {
		return fmt.Errorf("invalid passive port range %d..%d", c.Server.Passive.PortMin, c.Server.Passive.PortMax)
	}

	seenUsers := make(map[string]struct{}, len(c.Users))
	for _, u := range c.Users {
		if _, dup := seenUsers[u.Username]; dup {
			return fmt.Errorf("duplicate username %q in users config", u.Username)
		}
		seenUsers[u.Username] = struct{}{}
		if u.MaxUploadBPS < 0 || u.MaxDownloadBPS < 0 {
			return fmt.Errorf("user %q rate limits cannot be negative", u.Username)
		}
	}

	if c.IdleTimeoutDur, err = time.ParseDuration(c.Server.IdleTimeout); err != nil || c.IdleTimeoutDur <= 0 {
		return fmt.Errorf("invalid server.idle_timeout %q", c.Server.IdleTimeout)
	}
	if c.SweepIntervalDur, err = time.ParseDuration(c.Multipart.OrphanSweeper.Interval); err != nil || c.SweepIntervalDur <= 0 {
		return fmt.Errorf("invalid multipart.orphan_sweeper.interval %q", c.Multipart.OrphanSweeper.Interval)
	}
	if c.SweepMaxAgeDur, err = time.ParseDuration(c.Multipart.OrphanSweeper.MaxAge); err != nil || c.SweepMaxAgeDur <= 0 {
		return fmt.Errorf("invalid multipart.orphan_sweeper.max_age %q", c.Multipart.OrphanSweeper.MaxAge)
	}

	c.Multipart.DefaultPartSizeMiB = clampPartSizeMiB(c.Multipart.DefaultPartSizeMiB)
	if c.Multipart.UploadConcurrency <= 0 {
		c.Multipart.UploadConcurrency = 16
	}
	if c.Multipart.DownloadConcurrency <= 0 {
		c.Multipart.DownloadConcurrency = 16
	}
	if c.Multipart.SlabBufferMiB <= 0 {
		c.Multipart.SlabBufferMiB = 512
	}
	return nil
}
