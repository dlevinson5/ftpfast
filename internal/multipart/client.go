package multipart

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ftpfast/internal/ftp"
	"ftpfast/internal/manifest"
)

// ErrAborted is returned when a client transfer is cancelled (SIGINT/SIGTERM or ctx cancellation).
var ErrAborted = errors.New("transfer aborted")

const (
	retryAttempts = 3
	retryBase     = 150 * time.Millisecond
)

// ClientOptions configures the parallel multipart client coordinator.
type ClientOptions struct {
	Dial                ftp.DialOptions
	PartSize            int64
	UploadConcurrency   int
	DownloadConcurrency int
	UseXMP              bool
	// DisableMultipart forces plain single-stream FTP (STOR/RETR) for uploads and downloads.
	DisableMultipart bool
	ManifestDir      string
	DBPath           string
	Profile          string
	// OnProgress is called after each part completes with cumulative bytes done and the total.
	OnProgress func(done, total int64)
}

// TransferResult summarizes one completed transfer.
type TransferResult struct {
	Direction  string
	LocalPath  string
	RemotePath string
	UploadID   string
	Bytes      int64
	Parts      int
	Mode       string // "multipart", "stream", or "range"
	Duration   time.Duration
}

// ClientCoordinator drives parallel uploads/downloads over many FTP/FTPS sessions.
type ClientCoordinator struct {
	opts ClientOptions
	db   *manifest.ResumeDB
}

// NewClientCoordinator applies defaults and opens the local resume database.
func NewClientCoordinator(opts ClientOptions) (*ClientCoordinator, error) {
	opts.PartSize = manifest.ClampPartSize(opts.PartSize)
	if opts.UploadConcurrency < 1 {
		opts.UploadConcurrency = 1
	}
	if opts.DownloadConcurrency < 1 {
		opts.DownloadConcurrency = 1
	}
	if opts.Profile == "" {
		opts.Profile = "default"
	}
	if opts.Dial.UseTLS && opts.Dial.ClientSessionCache == nil {
		opts.Dial.ClientSessionCache = tls.NewLRUClientSessionCache(64)
	}
	if opts.ManifestDir == "" || opts.DBPath == "" {
		return nil, fmt.Errorf("ManifestDir and DBPath are required")
	}
	db, err := manifest.OpenResumeDB(opts.DBPath, opts.ManifestDir)
	if err != nil {
		return nil, err
	}
	return &ClientCoordinator{opts: opts, db: db}, nil
}

// SetDisableMultipart switches plain single-stream FTP on or off for later transfers.
func (c *ClientCoordinator) SetDisableMultipart(v bool) { c.opts.DisableMultipart = v }

// Dial opens one authenticated session using the coordinator's connection settings.
func (c *ClientCoordinator) Dial(ctx context.Context) (*ftp.Client, error) {
	cl, err := ftp.Dial(ctx, c.opts.Dial)
	return cl, c.ctxErr(ctx, err)
}

func (c *ClientCoordinator) ctxErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %v", ErrAborted, ctx.Err())
	}
	return err
}

func (c *ClientCoordinator) progress(done, total int64) {
	if c.opts.OnProgress != nil {
		c.opts.OnProgress(done, total)
	}
}

func backoff(ctx context.Context, attempt int) error {
	d := retryBase << attempt
	d += time.Duration(rand.Int63n(int64(100 * time.Millisecond))) //nolint:gosec // jitter only
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func permanent(err error) bool {
	return errors.Is(err, ftp.ErrAuthFailed) || errors.Is(err, ftp.ErrTLSFailed)
}

// Upload sends localPath to remotePath, using X-MP parallel parts when available.
func (c *ClientCoordinator) Upload(ctx context.Context, localPath, remotePath string) (*TransferResult, error) {
	start := time.Now()
	absLocal, err := filepath.Abs(localPath)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(absLocal)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", localPath)
	}
	total := st.Size()

	primary, err := c.Dial(ctx)
	if err != nil {
		if ctx.Err() != nil {
			if existing, _, ferr := c.db.Find(remotePath, absLocal); ferr != nil || existing == nil {
				if sid, ierr := manifest.NewUploadID(); ierr == nil {
					sid = "st-" + strings.TrimPrefix(sid, "mp-")
					sm := &manifest.Manifest{UploadID: sid, RemotePath: remotePath, LocalPath: absLocal, TotalSize: total, PartSize: c.opts.PartSize, StreamMode: true}
					_ = c.db.Upsert(manifest.ResumeEntry{UploadID: sid, Direction: "upload", Profile: c.opts.Profile, RemotePath: remotePath, LocalPath: absLocal, TotalSize: total, PartSize: c.opts.PartSize}, sm)
				}
			}
		}
		return nil, err
	}

	if c.opts.DisableMultipart || !c.opts.UseXMP || !primary.HasXMP() {
		defer primary.Close()
		sid, err := manifest.NewUploadID()
		if err != nil {
			return nil, err
		}
		sid = "st-" + strings.TrimPrefix(sid, "mp-")
		var prevID string
		if e, _, ferr := c.db.Find(remotePath, absLocal); ferr == nil && e != nil && e.Direction == "upload" {
			prevID = e.UploadID
		}
		sm := &manifest.Manifest{UploadID: sid, RemotePath: remotePath, LocalPath: absLocal, TotalSize: total, PartSize: c.opts.PartSize, StreamMode: true}
		_ = c.db.Upsert(manifest.ResumeEntry{UploadID: sid, Direction: "upload", Profile: c.opts.Profile, RemotePath: remotePath, LocalPath: absLocal, TotalSize: total, PartSize: c.opts.PartSize}, sm)
		if prevID != "" && prevID != sid {
			_ = c.db.Delete(prevID)
		}
		if err := primary.Stor(ctx, remotePath, 0, &countReader{r: f, total: total, report: c.progress}); err != nil {
			return nil, c.ctxErr(ctx, err)
		}
		_ = c.db.Delete(sid)
		c.progress(total, total)
		return &TransferResult{Direction: "upload", LocalPath: absLocal, RemotePath: remotePath,
			Bytes: total, Parts: 1, Mode: "stream", Duration: time.Since(start)}, nil
	}

	var prevEntry *manifest.ResumeEntry
	if e, _, ferr := c.db.Find(remotePath, absLocal); ferr == nil && e != nil && e.Direction == "upload" {
		prevEntry = e
	}
	uploadID, partSize, err := primary.SiteMPInit(c.opts.PartSize, total, remotePath)
	_ = primary.Close() // idle control sessions would hit the server idle timeout during long uploads
	if err != nil {
		return nil, c.ctxErr(ctx, err)
	}
	if prevEntry != nil && prevEntry.UploadID != uploadID {
		_ = c.db.Delete(prevEntry.UploadID)
	}

	m := &manifest.Manifest{
		UploadID:   uploadID,
		RemotePath: remotePath,
		LocalPath:  absLocal,
		TotalSize:  total,
		PartSize:   partSize,
		Parts:      manifest.PlanParts(total, partSize),
	}
	entry := manifest.ResumeEntry{UploadID: uploadID, Direction: "upload", Profile: c.opts.Profile,
		RemotePath: remotePath, LocalPath: absLocal, TotalSize: total, PartSize: partSize}
	if err := c.db.Upsert(entry, m); err != nil {
		return nil, err
	}
	return c.finishUpload(ctx, f, entry, m, m.Parts, start)
}

func (c *ClientCoordinator) finishUpload(ctx context.Context, f *os.File, entry manifest.ResumeEntry, m *manifest.Manifest, todo []manifest.PartRecord, start time.Time) (*TransferResult, error) {
	var mu sync.Mutex
	var done int64
	for _, p := range m.Parts {
		if p.Uploaded {
			done += p.Size
		}
	}
	err := c.uploadParts(ctx, f, m.UploadID, m.RemotePath, todo, func(rec manifest.PartRecord) {
		mu.Lock()
		m.Parts[rec.PartNumber-1] = rec
		_ = c.db.Upsert(entry, m)
		done += rec.Size
		d := done
		mu.Unlock()
		c.progress(d, m.TotalSize)
	})
	if err != nil {
		return nil, c.ctxErr(ctx, err)
	}
	if ctx.Err() != nil {
		return nil, c.ctxErr(ctx, ctx.Err())
	}

	var completeErr error
	for attempt := range retryAttempts {
		var cl *ftp.Client
		cl, completeErr = c.Dial(ctx)
		if completeErr == nil {
			completeErr = cl.SiteMPComplete(m.UploadID)
			_ = cl.Close()
		}
		if completeErr == nil || permanent(completeErr) || ftp.IsNotFound(completeErr) || ctx.Err() != nil {
			break
		}
		if backoff(ctx, attempt) != nil {
			break
		}
	}
	if completeErr != nil {
		return nil, c.ctxErr(ctx, completeErr)
	}
	if m.TotalSize == 0 {
		c.progress(0, 0)
	}
	_ = c.db.Delete(m.UploadID)
	return &TransferResult{Direction: "upload", LocalPath: m.LocalPath, RemotePath: m.RemotePath,
		UploadID: m.UploadID, Bytes: m.TotalSize, Parts: len(m.Parts), Mode: "multipart",
		Duration: time.Since(start)}, nil
}

func (c *ClientCoordinator) uploadParts(ctx context.Context, f *os.File, uploadID, remotePath string, todo []manifest.PartRecord, onDone func(manifest.PartRecord)) error {
	if len(todo) == 0 {
		return nil
	}
	workers := min(c.opts.UploadConcurrency, len(todo))
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan manifest.PartRecord)
	var firstErr error
	var once sync.Once
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var cl *ftp.Client
			defer func() { _ = cl.Close() }()
			for p := range jobs {
				if wctx.Err() != nil {
					continue
				}
				rec, err := c.uploadOnePart(wctx, &cl, f, uploadID, remotePath, p)
				if err != nil {
					once.Do(func() { firstErr = err; cancel() })
					continue
				}
				onDone(rec)
			}
		})
	}
feed:
	for _, p := range todo {
		select {
		case jobs <- p:
		case <-wctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

func (c *ClientCoordinator) uploadOnePart(ctx context.Context, cl **ftp.Client, f *os.File, uploadID, remotePath string, p manifest.PartRecord) (manifest.PartRecord, error) {
	hexSum, n, err := manifest.ComputeSHA256Hex(io.NewSectionReader(f, p.Offset, p.Size))
	if err != nil {
		return p, err
	}
	if n != p.Size {
		return p, fmt.Errorf("local file changed size: part %d read %d of %d bytes", p.PartNumber, n, p.Size)
	}
	var lastErr error
	for attempt := range retryAttempts {
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		if *cl == nil {
			*cl, lastErr = ftp.Dial(ctx, c.opts.Dial)
		}
		if lastErr == nil {
			lastErr = (*cl).SiteMPPartStor(ctx, uploadID, p.PartNumber, p.Size, hexSum, remotePath,
				io.NewSectionReader(f, p.Offset, p.Size))
			if lastErr == nil {
				p.Digest = manifest.FormatDigest(hexSum)
				p.Uploaded = true
				return p, nil
			}
			_ = (*cl).Close()
			*cl = nil
		}
		if ctx.Err() != nil || permanent(lastErr) {
			return p, lastErr
		}
		if backoff(ctx, attempt) != nil {
			return p, ctx.Err()
		}
	}
	return p, fmt.Errorf("part %d failed after %d attempts: %w", p.PartNumber, retryAttempts, lastErr)
}

// Download fetches remotePath into localPath using parallel REST+RETR ranges when supported.
// With resume=true, a matching partial download recorded in resume.db is continued.
func (c *ClientCoordinator) Download(ctx context.Context, remotePath, localPath string, resume bool) (*TransferResult, error) {
	start := time.Now()
	absLocal, err := filepath.Abs(localPath)
	if err != nil {
		return nil, err
	}
	primary, err := c.Dial(ctx)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absLocal), 0o755); err != nil {
		_ = primary.Close()
		return nil, err
	}
	partPath := absLocal + ".ftpfast.part"

	var total int64
	var sizeErr error
	if !c.opts.DisableMultipart {
		total, sizeErr = primary.Size(remotePath)
	} else if sz, err := primary.Size(remotePath); err == nil {
		total = sz // only used for progress display
	}
	if c.opts.DisableMultipart || sizeErr != nil {
		if sizeErr != nil && (ftp.IsNotFound(sizeErr) || permanent(sizeErr) || ctx.Err() != nil) {
			_ = primary.Close()
			return nil, c.ctxErr(ctx, sizeErr)
		}
		// Plain single-stream RETR: multipart disabled, or the server has no SIZE (e.g., 500/502).
		defer primary.Close()
		pf, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		n, dlErr := primary.RetrRange(ctx, remotePath, 0, -1, &countWriter{w: pf, total: total, report: c.progress})
		syncErr := pf.Sync()
		closeErr := pf.Close()
		if dlErr != nil {
			_ = os.Remove(partPath)
			return nil, c.ctxErr(ctx, dlErr)
		}
		if syncErr != nil {
			return nil, syncErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err := os.Rename(partPath, absLocal); err != nil {
			return nil, err
		}
		c.progress(n, n)
		return &TransferResult{Direction: "download", LocalPath: absLocal, RemotePath: remotePath,
			Bytes: n, Parts: 1, Mode: "stream", Duration: time.Since(start)}, nil
	}

	remoteModTime := ""
	if mt, merr := primary.Mdtm(remotePath); merr == nil {
		remoteModTime = mt.UTC().Format("20060102150405")
	}
	parallel := primary.HasRestStream() && c.opts.DownloadConcurrency > 1
	_ = primary.Close()

	var m *manifest.Manifest
	var entry manifest.ResumeEntry
	if e, mm, ferr := c.db.Find(remotePath, absLocal); ferr == nil && e != nil && e.Direction == "download" {
		sameMtime := mm != nil && mm.RemoteModTime == remoteModTime
		if _, serr := os.Stat(partPath); resume && mm != nil && mm.TotalSize == total && sameMtime && serr == nil {
			m, entry = mm, *e
		} else {
			_ = c.db.Delete(e.UploadID)
		}
	}
	if m == nil {
		id, err := manifest.NewUploadID()
		if err != nil {
			return nil, err
		}
		id = "dl-" + strings.TrimPrefix(id, "mp-")
		var parts []manifest.PartRecord
		if parallel && total > c.opts.PartSize {
			parts = manifest.PlanParts(total, c.opts.PartSize)
		} else if total > 0 {
			parts = []manifest.PartRecord{{PartNumber: 1, Offset: 0, Size: total}}
		}
		m = &manifest.Manifest{UploadID: id, RemotePath: remotePath, LocalPath: absLocal,
			TotalSize: total, PartSize: c.opts.PartSize, Parts: parts, RemoteModTime: remoteModTime}
		entry = manifest.ResumeEntry{UploadID: id, Direction: "download", Profile: c.opts.Profile,
			RemotePath: remotePath, LocalPath: absLocal, TotalSize: total, PartSize: c.opts.PartSize,
			RemoteModTime: remoteModTime}
		pf, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		if err := pf.Truncate(total); err != nil {
			_ = pf.Close()
			return nil, err
		}
		_ = pf.Close()
		if len(parts) > 1 {
			if err := c.db.Upsert(entry, m); err != nil {
				return nil, err
			}
		}
	}

	f, err := os.OpenFile(partPath, os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	var todo []manifest.PartRecord
	var done int64
	for _, p := range m.Parts {
		if p.Uploaded {
			done += p.Size
		} else {
			todo = append(todo, p)
		}
	}
	var mu sync.Mutex
	dlErr := c.downloadParts(ctx, f, remotePath, total, todo, func(rec manifest.PartRecord) {
		mu.Lock()
		m.Parts[rec.PartNumber-1] = rec
		if len(m.Parts) > 1 {
			_ = c.db.Upsert(entry, m)
		}
		done += rec.Size
		d := done
		mu.Unlock()
		c.progress(d, total)
	})
	syncErr := f.Sync()
	closeErr := f.Close()
	if dlErr != nil {
		return nil, c.ctxErr(ctx, dlErr)
	}
	if syncErr != nil {
		return nil, syncErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if st, err := os.Stat(partPath); err != nil || st.Size() != total {
		return nil, fmt.Errorf("downloaded size mismatch for %s", remotePath)
	}
	if err := os.Rename(partPath, absLocal); err != nil {
		return nil, err
	}
	_ = c.db.Delete(m.UploadID)
	if total == 0 {
		c.progress(0, 0)
	}
	mode := "range"
	if len(m.Parts) <= 1 {
		mode = "stream"
	}
	return &TransferResult{Direction: "download", LocalPath: absLocal, RemotePath: remotePath,
		UploadID: m.UploadID, Bytes: total, Parts: len(m.Parts), Mode: mode, Duration: time.Since(start)}, nil
}

func (c *ClientCoordinator) downloadParts(ctx context.Context, f *os.File, remotePath string, total int64, todo []manifest.PartRecord, onDone func(manifest.PartRecord)) error {
	if len(todo) == 0 {
		return nil
	}
	workers := min(c.opts.DownloadConcurrency, len(todo))
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan manifest.PartRecord)
	var firstErr error
	var once sync.Once
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var cl *ftp.Client
			defer func() { _ = cl.Close() }()
			for p := range jobs {
				if wctx.Err() != nil {
					continue
				}
				if err := c.downloadOnePart(wctx, &cl, f, remotePath, total, p); err != nil {
					once.Do(func() { firstErr = err; cancel() })
					continue
				}
				p.Uploaded = true
				onDone(p)
			}
		})
	}
feed:
	for _, p := range todo {
		select {
		case jobs <- p:
		case <-wctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

func (c *ClientCoordinator) downloadOnePart(ctx context.Context, cl **ftp.Client, f *os.File, remotePath string, total int64, p manifest.PartRecord) error {
	length := p.Size
	if p.Offset+p.Size == total {
		length = -1 // final range: read to EOF so the server finishes with a clean 226
	}
	var lastErr error
	for attempt := range retryAttempts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if *cl == nil {
			*cl, lastErr = ftp.Dial(ctx, c.opts.Dial)
		}
		if lastErr == nil {
			var n int64
			n, lastErr = (*cl).RetrRange(ctx, remotePath, p.Offset, length, io.NewOffsetWriter(f, p.Offset))
			if lastErr == nil && n != p.Size {
				lastErr = fmt.Errorf("range %d: got %d of %d bytes", p.PartNumber, n, p.Size)
			}
			if lastErr == nil {
				return nil
			}
			_ = (*cl).Close()
			*cl = nil
		}
		if ctx.Err() != nil || permanent(lastErr) || ftp.IsNotFound(lastErr) {
			return lastErr
		}
		if backoff(ctx, attempt) != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("range %d failed after %d attempts: %w", p.PartNumber, retryAttempts, lastErr)
}

// Resume continues incomplete transfers. target may be a local path or transfer ID; with no
// target and no remotePath, every incomplete transfer in resume.db is resumed.
func (c *ClientCoordinator) Resume(ctx context.Context, target, remotePath string) ([]*TransferResult, error) {
	var entries []manifest.ResumeEntry
	if target == "" && remotePath == "" {
		entries = c.db.List()
	} else {
		lookup := target
		if lookup != "" && !strings.HasPrefix(lookup, "mp-") && !strings.HasPrefix(lookup, "dl-") {
			if abs, err := filepath.Abs(lookup); err == nil {
				lookup = abs
			}
		}
		e, _, err := c.db.Find(remotePath, lookup)
		if err != nil || e == nil {
			return nil, fmt.Errorf("no resumable transfer found for %q %q", target, remotePath)
		}
		entries = []manifest.ResumeEntry{*e}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no incomplete transfers to resume")
	}

	var results []*TransferResult
	for _, e := range entries {
		var res *TransferResult
		var err error
		if e.Direction == "download" {
			res, err = c.Download(ctx, e.RemotePath, e.LocalPath, true)
		} else {
			res, err = c.resumeUpload(ctx, e)
		}
		if err != nil {
			return results, err
		}
		results = append(results, res)
	}
	return results, nil
}

func (c *ClientCoordinator) resumeUpload(ctx context.Context, e manifest.ResumeEntry) (*TransferResult, error) {
	start := time.Now()
	_, m, err := c.db.GetByID(e.UploadID)
	if err != nil || m == nil {
		_ = c.db.Delete(e.UploadID)
		return c.Upload(ctx, e.LocalPath, e.RemotePath)
	}
	f, err := os.Open(m.LocalPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	primary, err := c.Dial(ctx)
	if err != nil {
		return nil, err
	}
	if c.opts.DisableMultipart || !c.opts.UseXMP || !primary.HasXMP() {
		defer primary.Close()
		total := st.Size()
		var restOff int64
		if primary.HasRestStream() {
			if rSize, sErr := primary.Size(m.RemotePath); sErr == nil && rSize > 0 && rSize <= total {
				restOff = rSize
			}
		}
		if restOff < total {
			if err := primary.Stor(ctx, m.RemotePath, restOff, io.NewSectionReader(f, restOff, total-restOff)); err != nil {
				return nil, c.ctxErr(ctx, err)
			}
		}
		_ = c.db.Delete(e.UploadID)
		c.progress(total, total)
		return &TransferResult{Direction: "upload", LocalPath: m.LocalPath, RemotePath: m.RemotePath,
			Bytes: total, Parts: 1, Mode: "stream", Duration: time.Since(start)}, nil
	}
	rep, statusErr := primary.SiteMPStatus(m.RemotePath)
	_ = primary.Close()
	if statusErr != nil && !errors.Is(statusErr, ftp.ErrNoUpload) {
		return nil, c.ctxErr(ctx, statusErr)
	}
	if statusErr != nil || rep.UploadID != m.UploadID || rep.PartSize != m.PartSize || st.Size() != m.TotalSize {
		// Server state is gone or the local file changed size: start a fresh multipart upload.
		_ = c.db.Delete(m.UploadID)
		return c.Upload(ctx, m.LocalPath, m.RemotePath)
	}

	serverDigest := make(map[int]string, len(rep.Parts))
	for _, p := range rep.Parts {
		if p.Uploaded {
			serverDigest[p.PartNumber] = manifest.StripDigestPrefix(p.Digest)
		}
	}
	var todo []manifest.PartRecord
	for i, p := range m.Parts {
		localHex, n, err := manifest.ComputeSHA256Hex(io.NewSectionReader(f, p.Offset, p.Size))
		if err != nil {
			return nil, err
		}
		if n == p.Size && serverDigest[p.PartNumber] == localHex {
			m.Parts[i].Uploaded = true
			m.Parts[i].Digest = manifest.FormatDigest(localHex)
			continue
		}
		m.Parts[i].Uploaded = false
		m.Parts[i].Digest = ""
		todo = append(todo, m.Parts[i])
	}
	if err := c.db.Upsert(e, m); err != nil {
		return nil, err
	}
	return c.finishUpload(ctx, f, e, m, todo, start)
}

// Status returns the server-side status for remotePath (nil when none or remotePath is empty)
// plus matching local incomplete transfers.
func (c *ClientCoordinator) Status(ctx context.Context, remotePath string) (*manifest.StatusReport, []manifest.ResumeEntry, error) {
	var entries []manifest.ResumeEntry
	for _, e := range c.db.List() {
		if remotePath == "" || e.RemotePath == remotePath {
			entries = append(entries, e)
		}
	}
	if remotePath == "" {
		return nil, entries, nil
	}
	cl, err := c.Dial(ctx)
	if err != nil {
		return nil, entries, err
	}
	defer cl.Close()
	if !cl.HasXMP() {
		return nil, entries, nil
	}
	rep, err := cl.SiteMPStatus(remotePath)
	if errors.Is(err, ftp.ErrNoUpload) {
		return nil, entries, nil
	}
	return rep, entries, c.ctxErr(ctx, err)
}

// Abort aborts the server-side upload for remotePath and purges matching local resume state
// only after the server confirms the abort (or reports no active upload).
func (c *ClientCoordinator) Abort(ctx context.Context, remotePath string) (string, error) {
	var matchingIDs []string
	var localID string
	for _, e := range c.db.List() {
		if e.RemotePath == remotePath {
			localID = e.UploadID
			matchingIDs = append(matchingIDs, e.UploadID)
		}
	}
	purgeLocal := func() {
		for _, id := range matchingIDs {
			_ = c.db.Delete(id)
		}
	}

	cl, err := c.Dial(ctx)
	if err != nil {
		return "", err
	}
	defer cl.Close()
	if !cl.HasXMP() {
		if localID != "" {
			purgeLocal()
			return localID, nil
		}
		return "", ftp.ErrNoUpload
	}
	id, err := cl.SiteMPAbort(remotePath)
	if err == nil {
		purgeLocal()
		return id, nil
	}
	if errors.Is(err, ftp.ErrNoUpload) && localID != "" {
		purgeLocal()
		return localID, nil
	}
	return "", c.ctxErr(ctx, err)
}

// countReader reports cumulative bytes read so single-stream uploads show live progress.
type countReader struct {
	r      io.Reader
	total  int64
	done   int64
	report func(done, total int64)
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.done += int64(n)
	if n > 0 && c.done < c.total {
		c.report(c.done, c.total)
	}
	return n, err
}

// countWriter reports cumulative bytes written so single-stream downloads show live progress.
type countWriter struct {
	w      io.Writer
	total  int64
	done   int64
	report func(done, total int64)
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.done += int64(n)
	if n > 0 && c.total > 0 && c.done < c.total {
		c.report(c.done, c.total)
	}
	return n, err
}
