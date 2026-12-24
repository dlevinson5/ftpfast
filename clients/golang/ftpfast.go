package ftpfast

import (
	"context"
	"crypto/tls"
	"fmt"
	"sync"
	"time"
)

// FTPFast is the ftpfast client controller. It supports all standard FTP/FTPS
// operations and the multipart delivery verbs (SITE MPINIT, MPPART,
// MPCOMPLETE, MPSTATUS, MPABORT).
//
// The controller owns one control session for standard commands; control
// operations are serialised internally. Transfer methods (UploadFile,
// DownloadFile, ResumeUpload, ...) open their own sessions and may run
// concurrently with each other.
type FTPFast struct {
	cfg   FTPFastConfig
	cache tls.ClientSessionCache

	mu  sync.Mutex
	ctl *session
}

// New validates cfg, applies defaults and returns a controller. No network
// connection is made until the first operation (or [FTPFast.Connect]).
// Configuration problems are reported as errors matching [ErrConfig].
func New(cfg FTPFastConfig) (*FTPFast, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	f := &FTPFast{cfg: cfg}
	if cfg.TLS {
		f.cache = tls.NewLRUClientSessionCache(64)
	}
	return f, nil
}

// Config returns a copy of the effective (validated and normalised) configuration.
// The password is included; do not log it.
func (f *FTPFast) Config() FTPFastConfig { return f.cfg }

func (f *FTPFast) dial(ctx context.Context) (*session, error) {
	return dialSession(ctx, &f.cfg, f.cache)
}

// Connect opens and authenticates the control session. It is optional: every
// operation connects on demand.
func (f *FTPFast) Connect(ctx context.Context) error {
	return f.withControl(ctx, func(*session) error { return nil })
}

// Close sends QUIT (best effort) and releases the control session. It is
// idempotent, and the controller can be reused afterwards (it reconnects lazily).
func (f *FTPFast) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.ctl
	f.ctl = nil
	return s.close()
}

// IsConnected reports whether a control session is currently open.
func (f *FTPFast) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctl != nil && !f.ctl.broken.Load()
}

// withControl runs fn on the control session, connecting first if needed. A
// broken session is discarded so the next call reconnects.
func (f *FTPFast) withControl(ctx context.Context, fn func(s *session) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctl != nil && f.ctl.broken.Load() {
		_ = f.ctl.close()
		f.ctl = nil
	}
	if f.ctl == nil {
		s, err := f.dial(ctx)
		if err != nil {
			return err
		}
		f.ctl = s
	}
	s := f.ctl
	stop := s.watch(ctx)
	err := fn(s)
	stop()
	if ctx.Err() != nil && err != nil {
		err = abortErr(ctx)
	}
	if s.broken.Load() {
		_ = s.close()
		f.ctl = nil
	}
	return err
}

// Features returns the parsed FEAT response (upper-cased feature name to its arguments).
func (f *FTPFast) Features(ctx context.Context) (map[string]string, error) {
	var out map[string]string
	err := f.withControl(ctx, func(s *session) error {
		out = make(map[string]string, len(s.feats))
		for k, v := range s.feats {
			out[k] = v
		}
		return nil
	})
	return out, err
}

// SupportsMultipart reports whether the server advertised the X-MP extension.
func (f *FTPFast) SupportsMultipart(ctx context.Context) (bool, error) {
	var ok bool
	err := f.withControl(ctx, func(s *session) error { ok = s.hasXMP(); return nil })
	return ok, err
}

// Noop sends NOOP, verifying the control connection and keeping it alive.
func (f *FTPFast) Noop(ctx context.Context) error {
	return f.withControl(ctx, func(s *session) error { _, err := s.expect(200, "NOOP"); return err })
}

// Pwd returns the current working directory (PWD).
func (f *FTPFast) Pwd(ctx context.Context) (string, error) {
	var p string
	err := f.withControl(ctx, func(s *session) (err error) { p, err = s.pwd(); return })
	return p, err
}

// Cwd changes the working directory (CWD).
func (f *FTPFast) Cwd(ctx context.Context, path string) error {
	return f.withControl(ctx, func(s *session) error { _, err := s.expect(250, "CWD %s", path); return err })
}

// Cdup changes to the parent directory (CDUP).
func (f *FTPFast) Cdup(ctx context.Context) error {
	return f.withControl(ctx, func(s *session) error { _, err := s.expect(250, "CDUP"); return err })
}

// List returns the parsed LIST entries of path (the working directory when path is empty).
func (f *FTPFast) List(ctx context.Context, path string) ([]FileEntry, error) {
	var entries []FileEntry
	err := f.withControl(ctx, func(s *session) error {
		lines, err := s.readListing(ctx, "LIST", path)
		if err != nil {
			return err
		}
		now := time.Now()
		entries = make([]FileEntry, 0, len(lines))
		for _, l := range lines {
			entries = append(entries, parseListLine(l, now))
		}
		return nil
	})
	return entries, err
}

// ListNames returns the bare names of the entries of path (NLST).
func (f *FTPFast) ListNames(ctx context.Context, path string) ([]string, error) {
	var names []string
	err := f.withControl(ctx, func(s *session) (err error) {
		names, err = s.readListing(ctx, "NLST", path)
		return
	})
	return names, err
}

// Mkdir creates a single directory (MKD).
func (f *FTPFast) Mkdir(ctx context.Context, path string) error {
	return f.withControl(ctx, func(s *session) error { _, err := s.expect(257, "MKD %s", path); return err })
}

// MkdirAll creates path and any missing parents; existing directories are tolerated.
func (f *FTPFast) MkdirAll(ctx context.Context, path string) error {
	return f.withControl(ctx, func(s *session) error { return s.mkdirAll(path) })
}

// Rmdir removes an empty directory (RMD).
func (f *FTPFast) Rmdir(ctx context.Context, path string) error {
	return f.withControl(ctx, func(s *session) error { _, err := s.expect(250, "RMD %s", path); return err })
}

// Delete removes a file (DELE).
func (f *FTPFast) Delete(ctx context.Context, path string) error {
	return f.withControl(ctx, func(s *session) error { _, err := s.expect(250, "DELE %s", path); return err })
}

// Rename moves a remote file or directory (RNFR + RNTO).
func (f *FTPFast) Rename(ctx context.Context, from, to string) error {
	return f.withControl(ctx, func(s *session) error {
		if _, err := s.expect(350, "RNFR %s", from); err != nil {
			return err
		}
		_, err := s.expect(250, "RNTO %s", to)
		return err
	})
}

// Size returns the size in bytes of a remote file (SIZE).
func (f *FTPFast) Size(ctx context.Context, path string) (int64, error) {
	var n int64
	err := f.withControl(ctx, func(s *session) (err error) { n, err = s.size(path); return })
	return n, err
}

// ModifiedTime returns the modification time (UTC) of a remote file (MDTM).
func (f *FTPFast) ModifiedTime(ctx context.Context, path string) (time.Time, error) {
	var t time.Time
	err := f.withControl(ctx, func(s *session) (err error) { t, err = s.mdtm(path); return })
	return t, err
}

// Exists reports whether path is an existing remote file or directory.
func (f *FTPFast) Exists(ctx context.Context, path string) (bool, error) {
	var ok bool
	err := f.withControl(ctx, func(s *session) error {
		if _, err := s.size(path); err == nil {
			ok = true
			return nil
		}
		wd, err := s.pwd()
		if err != nil {
			return err
		}
		if _, err := s.expect(250, "CWD %s", path); err == nil {
			ok = true
			_, err = s.expect(250, "CWD %s", wd)
			return err
		}
		return nil
	})
	return ok, err
}

// MultipartStatus returns the server's view of the in-flight multipart upload
// for remotePath (SITE MPSTATUS). It returns nil, nil when there is no active
// upload or the server does not support multipart.
func (f *FTPFast) MultipartStatus(ctx context.Context, remotePath string) (*MultipartStatus, error) {
	var rep *MultipartStatus
	err := f.withControl(ctx, func(s *session) (err error) {
		if !s.hasXMP() {
			return nil
		}
		rep, err = s.mpStatus(remotePath)
		return
	})
	return rep, err
}

// MultipartAbort aborts the in-flight multipart upload for remotePath (SITE
// MPABORT) and returns its upload id. It returns [ErrNoUpload] when nothing is
// in flight and [ErrUnsupported] when the server lacks the X-MP extension.
func (f *FTPFast) MultipartAbort(ctx context.Context, remotePath string) (string, error) {
	var id string
	err := f.withControl(ctx, func(s *session) (err error) {
		if !s.hasXMP() {
			return ErrUnsupported
		}
		id, err = s.mpAbort(remotePath)
		return
	})
	return id, err
}

// String describes the configuration without secrets.
func (f *FTPFast) String() string {
	c := f.cfg
	return fmt.Sprintf("FTPFast{%s:%d user=%s tls=%t partSizeMiB=%d upload=%d download=%d multipart=%t}",
		c.Host, c.Port, c.Username, c.TLS, c.PartSizeMiB, c.UploadConcurrency, c.DownloadConcurrency,
		!c.DisableMultipart && c.UseXmpExtensions)
}
