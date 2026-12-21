package config

import (
	"fmt"
	"os"
	"path/filepath"
)

// defaultStateDir is the per-user temp directory used for manifests and the
// resume database when no state paths are configured.
func defaultStateDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("ftpfast-%d", os.Getuid()))
}

type ClientConfig struct {
	Profile          string            `json:"profile"`
	Connection       ConnectionSection `json:"connection"`
	Transfer         TransferSection   `json:"transfer"`
	State            StateSection      `json:"state"`
	TLSMinVersionVal uint16            `json:"-"`
}

type ConnectionSection struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	PasswordFile       string `json:"password_file"`
	TLS                bool   `json:"tls"`
	TLSMinVersion      string `json:"tls_min_version"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
}

type TransferSection struct {
	PartSizeMiB         int64 `json:"part_size_mib"`
	UploadConcurrency   int   `json:"upload_concurrency"`
	DownloadConcurrency int   `json:"download_concurrency"`
	UseXMPExtensions    bool  `json:"use_xmp_extensions"`
	Progress            bool  `json:"progress"`
}

type StateSection struct {
	ManifestDir string `json:"manifest_dir"`
	DBPath      string `json:"db_path"`
}

// DefaultClientConfig returns a ClientConfig populated with SPEC.md §4 defaults.
func DefaultClientConfig() *ClientConfig {
	cfg := &ClientConfig{
		Profile: "default",
		Connection: ConnectionSection{
			Host:          "127.0.0.1",
			Port:          2121,
			TLS:           true,
			TLSMinVersion: "1.2",
		},
		Transfer: TransferSection{
			PartSizeMiB:         16,
			UploadConcurrency:   16,
			DownloadConcurrency: 16,
			UseXMPExtensions:    true,
			Progress:            true,
		},
		State: StateSection{
			ManifestDir: filepath.Join(defaultStateDir(), "manifests"),
			DBPath:      filepath.Join(defaultStateDir(), "resume.db"),
		},
	}
	_ = cfg.Validate()
	return cfg
}

// Validate normalizes client paths, clamps transfer settings, and checks TLS config.
func (c *ClientConfig) Validate() error {
	var err error
	if c.Connection.PasswordFile, err = ExpandPath(c.Connection.PasswordFile); err != nil {
		return err
	}
	if c.State.ManifestDir, err = ExpandPath(c.State.ManifestDir); err != nil {
		return err
	}
	if c.State.DBPath, err = ExpandPath(c.State.DBPath); err != nil {
		return err
	}
	c.TLSMinVersionVal, err = ParseTLSMinVersion(c.Connection.TLSMinVersion)
	if err != nil {
		return err
	}
	if c.Connection.Port < 1 || c.Connection.Port > 65535 {
		return fmt.Errorf("invalid connection.port %d", c.Connection.Port)
	}
	c.Transfer.PartSizeMiB = clampPartSizeMiB(c.Transfer.PartSizeMiB)
	if c.Transfer.UploadConcurrency <= 0 {
		c.Transfer.UploadConcurrency = 16
	}
	if c.Transfer.DownloadConcurrency <= 0 {
		c.Transfer.DownloadConcurrency = 16
	}
	return nil
}
