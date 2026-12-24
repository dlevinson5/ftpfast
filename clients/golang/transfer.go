package ftpfast

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	retryAttempts = 3
	retryBase     = 150 * time.Millisecond
)

// tracker serialises progress callbacks and keeps done monotonic.
type tracker struct {
	mu       sync.Mutex
	cb       ProgressFunc
	done     int64
	total    int64
	last     int64
	reported bool
}

func (f *FTPFast) newTracker(opts *TransferOptions, total int64) *tracker {
	cb := f.cfg.OnProgress
	if opts != nil && opts.OnProgress != nil {
		cb = opts.OnProgress
	}
	return &tracker{cb: cb, total: total}
}

func (t *tracker) add(n int64) {
	if t == nil || n <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.done += n
	if t.total >= 0 && t.done > t.total {
		t.done = t.total
	}
	if t.cb == nil {
		return
	}
	t.last, t.reported = t.done, true
	t.cb(t.done, t.total)
}

// finish emits the final (total,total) callback unless it was already reported.
func (t *tracker) finish() {
	if t == nil || t.cb == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	total := t.total
	if total < 0 {
		total = t.done
	}
	if !t.reported || t.last != total {
		t.last, t.reported = total, true
		t.cb(total, total)
	}
}

type countReader struct {
	r io.Reader
	t *tracker
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.t.add(int64(n))
	return n, err
}

type countWriter struct {
	w io.Writer
	t *tracker
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.t.add(int64(n))
	return n, err
}

type partSpec struct {
	Number int
	Offset int64
	Size   int64
}

// planParts partitions [0,total) into 1-indexed parts of partSize bytes.
func planParts(total, partSize int64) []partSpec {
	if total <= 0 || partSize <= 0 {
		return nil
	}
	n := (total + partSize - 1) / partSize
	parts := make([]partSpec, 0, n)
	var off int64
	for i := int64(1); i <= n; i++ {
		sz := partSize
		if off+sz > total {
			sz = total - off
		}
		parts = append(parts, partSpec{Number: int(i), Offset: off, Size: sz})
		off += sz
	}
	return parts
}

func backoff(ctx context.Context, attempt int) error {
	d := retryBase << uint(attempt)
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

// multipartAllowed applies the config, per-call options and the server's FEAT.
func (f *FTPFast) multipartAllowed(opts *TransferOptions, upload bool) bool {
	if f.cfg.DisableMultipart {
		return false
	}
	if opts != nil && opts.Multipart != nil && !*opts.Multipart {
		return false
	}
	return !upload || f.cfg.UseXmpExtensions
}

// UploadFile uploads a local file to remotePath. It uses parallel multipart
// parts (SITE MPINIT/MPPART/MPCOMPLETE) when the configuration, the options
// and the server allow it, and a plain single-stream STOR otherwise. opts may be nil.
//
// If a multipart upload fails it is left on the server so that [FTPFast.ResumeUpload]
// can continue it; use [FTPFast.MultipartAbort] to discard it.
func (f *FTPFast) UploadFile(ctx context.Context, localPath, remotePath string, opts *TransferOptions) (*TransferResult, error) {
	file, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%w: %s is a directory", ErrFTPFast, localPath)
	}
	return f.upload(ctx, file, st.Size(), localPath, remotePath, opts)
}

// UploadBytes uploads an in-memory buffer to remotePath, with the same
// multipart rules as [FTPFast.UploadFile]. opts may be nil.
func (f *FTPFast) UploadBytes(ctx context.Context, data []byte, remotePath string, opts *TransferOptions) (*TransferResult, error) {
	return f.upload(ctx, bytes.NewReader(data), int64(len(data)), "", remotePath, opts)
}

func (f *FTPFast) upload(ctx context.Context, src io.ReaderAt, total int64, localPath, remotePath string, opts *TransferOptions) (*TransferResult, error) {
	start := time.Now()
	prog := f.newTracker(opts, total)
	primary, err := f.dial(ctx)
	if err != nil {
		return nil, err
	}
	if !f.multipartAllowed(opts, true) || !primary.hasXMP() {
		defer primary.close()
		if err := primary.stor(ctx, remotePath, 0, &countReader{r: io.NewSectionReader(src, 0, total), t: prog}); err != nil {
			return nil, err
		}
		prog.finish()
		return newResult("upload", localPath, remotePath, "", ModeStream, total, 1, start), nil
	}

	uploadID, partSize, err := primary.mpInit(f.cfg.partSize(), total, remotePath)
	_ = primary.close() // an idle control session would hit the server idle timeout during a long upload
	if err != nil {
		return nil, err
	}
	parts := planParts(total, partSize)
	if err := f.uploadParts(ctx, src, uploadID, remotePath, parts, prog); err != nil {
		return nil, err
	}
	if err := f.completeUpload(ctx, uploadID); err != nil {
		return nil, err
	}
	prog.finish()
	return newResult("upload", localPath, remotePath, uploadID, ModeMultipart, total, len(parts), start), nil
}

func (f *FTPFast) uploadParts(ctx context.Context, src io.ReaderAt, uploadID, remotePath string, todo []partSpec, prog *tracker) error {
	if len(todo) == 0 {
		return nil
	}
	workers := min(f.cfg.UploadConcurrency, len(todo))
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan partSpec)
	var firstErr error
	var once sync.Once
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var s *session
			defer func() { _ = s.close() }()
			for p := range jobs {
				if wctx.Err() != nil {
					continue
				}
				if err := f.uploadOnePart(wctx, &s, src, uploadID, remotePath, p); err != nil {
					once.Do(func() { firstErr = err; cancel() })
					continue
				}
				prog.add(p.Size)
			}
		}()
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
		return abortErr(ctx)
	}
	return firstErr
}

func (f *FTPFast) uploadOnePart(ctx context.Context, s **session, src io.ReaderAt, uploadID, remotePath string, p partSpec) error {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(src, p.Offset, p.Size))
	if err != nil {
		return err
	}
	if n != p.Size {
		return fmt.Errorf("%w: source changed size: part %d read %d of %d bytes", ErrFTPFast, p.Number, n, p.Size)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	var lastErr error
	for attempt := 0; attempt < retryAttempts; attempt++ {
		if ctx.Err() != nil {
			return abortErr(ctx)
		}
		if *s == nil {
			*s, lastErr = f.dial(ctx)
		}
		if lastErr == nil {
			lastErr = (*s).mpPartStor(ctx, uploadID, p.Number, p.Size, sum, remotePath, io.NewSectionReader(src, p.Offset, p.Size))
			if lastErr == nil {
				return nil
			}
			_ = (*s).close()
			*s = nil
		}
		if ctx.Err() != nil || isPermanent(lastErr) {
			return lastErr
		}
		if backoff(ctx, attempt) != nil {
			return abortErr(ctx)
		}
	}
	return fmt.Errorf("part %d failed after %d attempts: %w", p.Number, retryAttempts, lastErr)
}

func (f *FTPFast) completeUpload(ctx context.Context, uploadID string) error {
	var err error
	for attempt := 0; attempt < retryAttempts; attempt++ {
		var s *session
		s, err = f.dial(ctx)
		if err == nil {
			err = s.mpComplete(uploadID)
			_ = s.close()
		}
		if err == nil || isPermanent(err) || errors.Is(err, ErrNotFound) || ctx.Err() != nil {
			break
		}
		if backoff(ctx, attempt) != nil {
			break
		}
	}
	if err != nil && ctx.Err() != nil {
		return abortErr(ctx)
	}
	return err
}

// ResumeUpload continues an interrupted multipart upload of localPath to
// remotePath. It asks the server which parts it already holds (SITE
// MPSTATUS), re-verifies them against the local bytes by SHA-256, uploads only
// the missing or changed parts and commits with SITE MPCOMPLETE. If no
// matching upload is in flight a fresh upload is started. Without multipart
// support it continues a plain upload with REST when the server allows it.
func (f *FTPFast) ResumeUpload(ctx context.Context, localPath, remotePath string, opts *TransferOptions) (*TransferResult, error) {
	start := time.Now()
	file, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return nil, err
	}
	total := st.Size()

	primary, err := f.dial(ctx)
	if err != nil {
		return nil, err
	}
	if !f.multipartAllowed(opts, true) || !primary.hasXMP() {
		defer primary.close()
		var restOff int64
		if primary.hasRestStream() {
			if rs, sErr := primary.size(remotePath); sErr == nil && rs > 0 && rs <= total {
				restOff = rs
			}
		}
		prog := f.newTracker(opts, total)
		prog.add(restOff)
		if restOff < total {
			r := io.NewSectionReader(file, restOff, total-restOff)
			if err := primary.stor(ctx, remotePath, restOff, &countReader{r: r, t: prog}); err != nil {
				return nil, err
			}
		}
		prog.finish()
		return newResult("upload", localPath, remotePath, "", ModeStream, total, 1, start), nil
	}
	rep, err := primary.mpStatus(remotePath)
	_ = primary.close()
	if err != nil {
		return nil, err
	}
	if rep == nil || rep.PartSize <= 0 || rep.TotalSize != total {
		return f.upload(ctx, file, total, localPath, remotePath, opts)
	}

	have := make(map[int]string, len(rep.Parts))
	for _, p := range rep.Parts {
		if p.Uploaded {
			have[p.PartNumber] = strings.TrimPrefix(p.Digest, "sha256:")
		}
	}
	prog := f.newTracker(opts, total)
	parts := planParts(total, rep.PartSize)
	var todo []partSpec
	for _, p := range parts {
		h := sha256.New()
		n, err := io.Copy(h, io.NewSectionReader(file, p.Offset, p.Size))
		if err != nil {
			return nil, err
		}
		if n == p.Size && have[p.Number] == hex.EncodeToString(h.Sum(nil)) {
			prog.add(p.Size)
			continue
		}
		todo = append(todo, p)
	}
	if err := f.uploadParts(ctx, file, rep.UploadID, remotePath, todo, prog); err != nil {
		return nil, err
	}
	if err := f.completeUpload(ctx, rep.UploadID); err != nil {
		return nil, err
	}
	prog.finish()
	return newResult("upload", localPath, remotePath, rep.UploadID, ModeMultipart, total, len(parts), start), nil
}

// DownloadFile downloads remotePath to localPath, creating missing parent
// directories. It uses parallel REST + RETR ranges when allowed and the server
// supports REST STREAM, and a single RETR stream otherwise. The data is written
// to localPath+".ftpfast.part" and renamed once complete. opts may be nil.
func (f *FTPFast) DownloadFile(ctx context.Context, remotePath, localPath string, opts *TransferOptions) (*TransferResult, error) {
	start := time.Now()
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return nil, err
	}
	partPath := localPath + ".ftpfast.part"
	multipart := f.multipartAllowed(opts, false)

	primary, err := f.dial(ctx)
	if err != nil {
		return nil, err
	}
	total := int64(-1)
	sz, sizeErr := primary.size(remotePath)
	if sizeErr == nil {
		total = sz
	} else if multipart && (errors.Is(sizeErr, ErrNotFound) || isPermanent(sizeErr) || ctx.Err() != nil) {
		_ = primary.close()
		if ctx.Err() != nil {
			return nil, abortErr(ctx)
		}
		return nil, sizeErr
	}
	prog := f.newTracker(opts, total)

	partSize := f.cfg.partSize()
	parallel := multipart && total > partSize && primary.hasRestStream() && f.cfg.DownloadConcurrency > 1
	if !parallel {
		defer primary.close()
		pf, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		n, dlErr := primary.retrRange(ctx, remotePath, 0, -1, &countWriter{w: pf, t: prog})
		syncErr := pf.Sync()
		closeErr := pf.Close()
		if dlErr != nil {
			_ = os.Remove(partPath)
			return nil, dlErr
		}
		if syncErr != nil {
			return nil, syncErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err := os.Rename(partPath, localPath); err != nil {
			return nil, err
		}
		prog.finish()
		return newResult("download", localPath, remotePath, "", ModeStream, n, 1, start), nil
	}
	_ = primary.close()

	pf, err := os.OpenFile(partPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	if err := pf.Truncate(total); err != nil {
		_ = pf.Close()
		return nil, err
	}
	parts := planParts(total, partSize)
	dlErr := f.downloadParts(ctx, pf, remotePath, total, parts, prog)
	syncErr := pf.Sync()
	closeErr := pf.Close()
	if dlErr != nil {
		_ = os.Remove(partPath)
		return nil, dlErr
	}
	if syncErr != nil {
		return nil, syncErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if st, err := os.Stat(partPath); err != nil || st.Size() != total {
		return nil, fmt.Errorf("%w: downloaded size mismatch for %s", ErrFTPFast, remotePath)
	}
	if err := os.Rename(partPath, localPath); err != nil {
		return nil, err
	}
	prog.finish()
	return newResult("download", localPath, remotePath, "", ModeRange, total, len(parts), start), nil
}

// DownloadBytes downloads remotePath into memory using a single stream. It is
// intended for small files; use [FTPFast.DownloadFile] for large ones.
func (f *FTPFast) DownloadBytes(ctx context.Context, remotePath string, opts *TransferOptions) ([]byte, *TransferResult, error) {
	start := time.Now()
	s, err := f.dial(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer s.close()
	total := int64(-1)
	if sz, err := s.size(remotePath); err == nil {
		total = sz
	}
	prog := f.newTracker(opts, total)
	var buf bytes.Buffer
	n, err := s.retrRange(ctx, remotePath, 0, -1, &countWriter{w: &buf, t: prog})
	if err != nil {
		return nil, nil, err
	}
	prog.finish()
	return buf.Bytes(), newResult("download", "", remotePath, "", ModeStream, n, 1, start), nil
}

func (f *FTPFast) downloadParts(ctx context.Context, dst io.WriterAt, remotePath string, total int64, todo []partSpec, prog *tracker) error {
	workers := min(f.cfg.DownloadConcurrency, len(todo))
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan partSpec)
	var firstErr error
	var once sync.Once
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var s *session
			defer func() { _ = s.close() }()
			for p := range jobs {
				if wctx.Err() != nil {
					continue
				}
				if err := f.downloadOnePart(wctx, &s, dst, remotePath, total, p, prog); err != nil {
					once.Do(func() { firstErr = err; cancel() })
				}
			}
		}()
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
		return abortErr(ctx)
	}
	return firstErr
}

// rangeWriter writes sequentially starting at an offset of dst.
type rangeWriter struct {
	dst io.WriterAt
	off int64
}

func (w *rangeWriter) Write(p []byte) (int, error) {
	n, err := w.dst.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}

func (f *FTPFast) downloadOnePart(ctx context.Context, s **session, dst io.WriterAt, remotePath string, total int64, p partSpec, prog *tracker) error {
	length := p.Size
	if p.Offset+p.Size == total {
		length = -1 // final range: read to EOF so the server finishes with a clean 226
	}
	var lastErr error
	for attempt := 0; attempt < retryAttempts; attempt++ {
		if ctx.Err() != nil {
			return abortErr(ctx)
		}
		if *s == nil {
			*s, lastErr = f.dial(ctx)
		}
		if lastErr == nil {
			var n int64
			n, lastErr = (*s).retrRange(ctx, remotePath, p.Offset, length, &rangeWriter{dst: dst, off: p.Offset})
			if lastErr == nil && n != p.Size {
				lastErr = fmt.Errorf("%w: range %d: got %d of %d bytes", ErrFTPFast, p.Number, n, p.Size)
			}
			if lastErr == nil {
				prog.add(p.Size)
				return nil
			}
			_ = (*s).close()
			*s = nil
		}
		if ctx.Err() != nil || isPermanent(lastErr) || errors.Is(lastErr, ErrNotFound) {
			return lastErr
		}
		if backoff(ctx, attempt) != nil {
			return abortErr(ctx)
		}
	}
	return fmt.Errorf("range %d failed after %d attempts: %w", p.Number, retryAttempts, lastErr)
}
