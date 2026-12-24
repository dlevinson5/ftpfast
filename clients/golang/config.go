package ftpfast

import (
	"crypto/tls"
	"fmt"
	"os"
	"strings"
)

// Default values of [FTPFastConfig]; they mirror the ftpfast command line client.
const (
	DefaultHost                = "127.0.0.1"
	DefaultPort                = 2121
	DefaultPartSizeMiB         = 16
	DefaultConcurrency         = 16
	DefaultTimeoutMs           = 30000
	MinPartSizeMiB             = 5
	MaxPartSizeMiB             = 5120
	passwordEnv                = "FTPFAST_PASSWORD"
	defaultTLSMinVersion       = "1.2"
	bytesPerMiB          int64 = 1 << 20
)

// ProgressFunc receives cumulative progress. done is the number of bytes
// transferred so far and total the size of the transfer (-1 when unknown).
// Calls are serialised and done never decreases.
type ProgressFunc func(done, total int64)

// FTPFastConfig holds every setting of the ftpfast client. It corresponds to
// the options of the ftpfast command line client. Start from [DefaultConfig]
// and override fields; numeric and string fields left at their zero value are
// normalised to their defaults by [New].
type FTPFastConfig struct {
	// Host is the server host name or IP address (default "127.0.0.1").
	Host string
	// Port is the control connection port (default 2121).
	Port int
	// Username is the login name.
	Username string
	// Password is the login password. When empty, PasswordFile is read, and
	// then the FTPFAST_PASSWORD environment variable.
	Password string
	// PasswordFile is the path of a file that holds the password (trailing newline trimmed).
	PasswordFile string
	// TLS enables explicit FTPS (AUTH TLS, PBSZ 0, PROT P). Default true.
	TLS bool
	// TLSMinVersion is the minimum TLS version, "1.2" (default) or "1.3".
	TLSMinVersion string
	// InsecureSkipVerify skips TLS certificate verification (self-signed test servers).
	InsecureSkipVerify bool
	// PartSizeMiB is the multipart part size in MiB, clamped to 5..5120 (default 16).
	PartSizeMiB int64
	// UploadConcurrency is the number of parallel part uploads (default 16).
	UploadConcurrency int
	// DownloadConcurrency is the number of parallel range downloads (default 16).
	DownloadConcurrency int
	// DisableMultipart forces plain single-stream STOR/RETR in both directions.
	DisableMultipart bool
	// UseXmpExtensions allows uploads to use the X-MP verbs (default true).
	UseXmpExtensions bool
	// TimeoutMs is the connect, TLS handshake and per-command reply timeout in milliseconds (default 30000).
	TimeoutMs int
	// OnProgress is called as transfers progress. A per-call TransferOptions.OnProgress overrides it.
	OnProgress ProgressFunc

	tlsMin uint16
}

// DefaultConfig returns an [FTPFastConfig] populated with the default
// settings of the ftpfast command line client.
func DefaultConfig() FTPFastConfig {
	return FTPFastConfig{
		Host:                DefaultHost,
		Port:                DefaultPort,
		TLS:                 true,
		TLSMinVersion:       defaultTLSMinVersion,
		PartSizeMiB:         DefaultPartSizeMiB,
		UploadConcurrency:   DefaultConcurrency,
		DownloadConcurrency: DefaultConcurrency,
		UseXmpExtensions:    true,
		TimeoutMs:           DefaultTimeoutMs,
	}
}

// normalize validates c and applies defaults. It returns an error matching [ErrConfig].
func (c *FTPFastConfig) normalize() error {
	if c.Host == "" {
		c.Host = DefaultHost
	}
	if c.Port == 0 {
		c.Port = DefaultPort
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("%w: invalid port %d", ErrConfig, c.Port)
	}
	switch strings.TrimSpace(c.TLSMinVersion) {
	case "", "1.2":
		c.TLSMinVersion = defaultTLSMinVersion
		c.tlsMin = tls.VersionTLS12
	case "1.3":
		c.TLSMinVersion = "1.3"
		c.tlsMin = tls.VersionTLS13
	default:
		return fmt.Errorf("%w: unsupported tlsMinVersion %q (use \"1.2\" or \"1.3\")", ErrConfig, c.TLSMinVersion)
	}
	if c.PartSizeMiB <= 0 {
		c.PartSizeMiB = DefaultPartSizeMiB
	}
	if c.PartSizeMiB < MinPartSizeMiB {
		c.PartSizeMiB = MinPartSizeMiB
	}
	if c.PartSizeMiB > MaxPartSizeMiB {
		c.PartSizeMiB = MaxPartSizeMiB
	}
	if c.UploadConcurrency <= 0 {
		c.UploadConcurrency = DefaultConcurrency
	}
	if c.DownloadConcurrency <= 0 {
		c.DownloadConcurrency = DefaultConcurrency
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = DefaultTimeoutMs
	}
	if c.Password == "" && c.PasswordFile != "" {
		b, err := os.ReadFile(c.PasswordFile)
		if err != nil {
			return fmt.Errorf("%w: cannot read passwordFile: %v", ErrConfig, err)
		}
		c.Password = strings.TrimRight(string(b), "\r\n")
	}
	if c.Password == "" {
		c.Password = os.Getenv(passwordEnv)
	}
	return nil
}

func (c *FTPFastConfig) partSize() int64 { return c.PartSizeMiB * bytesPerMiB }

// TransferOptions are optional per-call overrides for transfer methods. A nil
// *TransferOptions means "use the controller configuration".
type TransferOptions struct {
	// Multipart, when non-nil and false, forces single-stream transfer for this call.
	// A true value is equivalent to nil: multipart cannot be forced on a server without X-MP.
	Multipart *bool
	// OnProgress overrides FTPFastConfig.OnProgress for this call.
	OnProgress ProgressFunc
}

// Bool returns a pointer to v, for use with [TransferOptions.Multipart].
func Bool(v bool) *bool { return &v }
