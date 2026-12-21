package multipart_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ftpfast/internal/manifest"
	"ftpfast/internal/multipart"
	"ftpfast/internal/telemetry"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestResolveUserPathAndRejectTraversal(t *testing.T) {
	base := t.TempDir()
	userRoot, err := multipart.ResolveUserRoot(base, "prod-media/ingest/media-ingest")
	if err != nil {
		t.Fatalf("ResolveUserRoot failed: %v", err)
	}
	if err := os.MkdirAll(userRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	vp, fp, err := multipart.ResolveUserPath(userRoot, "/sub/dir", "../a/b.bin")
	if err != nil {
		t.Fatalf("ResolveUserPath failed: %v", err)
	}
	if vp != "/sub/a/b.bin" {
		t.Fatalf("virtualPath = %q, want /sub/a/b.bin", vp)
	}
	if fp != filepath.Join(userRoot, "sub", "a", "b.bin") {
		t.Fatalf("fsPath = %q, want under %q", fp, userRoot)
	}

	// Explicit ".." escape attempts from root must never leave userRoot:
	// per SPEC.md §5 ("Normalize paths with path.Clean, deny .. escapes outside <home_dir>/"),
	// raw ".." traversal above virtual "/" must be rejected with ErrPathEscape!
	_, _, err = multipart.ResolveUserPath(userRoot, "/", "../../etc/passwd")
	if !errors.Is(err, multipart.ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape for ../../etc/passwd, got %v", err)
	}
}

func TestResolveUserPathRejectsSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("topsecret"), 0o600); err != nil {
		t.Fatal(err)
	}

	userRoot, err := multipart.ResolveUserRoot(base, "prod/user1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(userRoot, "escape-link")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}

	_, _, err = multipart.ResolveUserPath(userRoot, "/", "escape-link/secret.txt")
	if !errors.Is(err, multipart.ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape for symlink escape, got %v", err)
	}
}

func TestEngineParallelWritePartAndAtomicCommit(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	dataDir := filepath.Join(tmp, "data")
	metrics := telemetry.NewMetrics()
	log := telemetry.NewLogger(io.Discard, "json", "error")

	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:            stateDir,
		DefaultPartSize:     manifest.MinPartSize,
		UploadConcurrency:   4,
		DownloadConcurrency: 4,
		SlabBufferBytes:     64 << 20,
		SpillToDisk:         true,
		SyncOnCommit:        true,
	}, metrics, log)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}

	partSize := manifest.MinPartSize // 5 MiB
	totalSize := 3*partSize + 123
	payload := make([]byte, totalSize)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}

	destPath := filepath.Join(dataDir, "prod", "ingest", "master.mov")
	m, err := eng.InitUpload("media-ingest", "/master.mov", destPath, partSize, totalSize)
	if err != nil {
		t.Fatalf("InitUpload failed: %v", err)
	}

	// Bad digest attempt on part 1 must fail and not mark uploaded
	_, badErr := eng.WritePart(context.Background(), "media-ingest", m.UploadID, 1, partSize, "0000000000000000000000000000000000000000000000000000000000000000", bytes.NewReader(payload[:partSize]))
	if badErr == nil {
		t.Fatalf("expected digest mismatch error, got nil")
	}

	// Upload parts out-of-order concurrently: 4, 2, 1, 3
	order := []int{4, 2, 1, 3}
	var wg sync.WaitGroup
	errCh := make(chan error, len(order))
	for _, pn := range order {
		partNum := pn
		wg.Go(func() {
			off := int64(partNum-1) * partSize
			end := min(off+partSize, totalSize)
			slice := payload[off:end]
			_, wErr := eng.WritePart(context.Background(), "media-ingest", m.UploadID, partNum, int64(len(slice)), sha256HexBytes(slice), bytes.NewReader(slice))
			if wErr != nil {
				errCh <- wErr
			}
		})
	}
	wg.Wait()
	close(errCh)
	for wErr := range errCh {
		t.Fatalf("WritePart failed: %v", wErr)
	}

	// Before CompleteUpload, destination path must not exist
	if _, err := os.Stat(destPath); !os.IsNotExist(err) {
		t.Fatalf("destination file existed before CompleteUpload: err=%v", err)
	}

	committedSize, finalHex, err := eng.CompleteUpload(context.Background(), "media-ingest", m.UploadID)
	if err != nil {
		t.Fatalf("CompleteUpload failed: %v", err)
	}
	if committedSize != totalSize || finalHex != sha256HexBytes(payload) {
		t.Fatalf("CompleteUpload = (%d, %s), want (%d, %s)", committedSize, finalHex, totalSize, sha256HexBytes(payload))
	}

	gotBytes, err := os.ReadFile(destPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("committed file mismatch: err=%v len=%d", err, len(gotBytes))
	}
	if _, err := os.Stat(filepath.Join(stateDir, m.UploadID)); !os.IsNotExist(err) {
		t.Fatalf("expected staging directory removed after CompleteUpload")
	}
	if metrics.Snapshot().PartsUploaded != 4 {
		t.Fatalf("PartsUploaded = %d, want 4", metrics.Snapshot().PartsUploaded)
	}
}

func TestEngineZeroByteComplete(t *testing.T) {
	tmp := t.TempDir()
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:        filepath.Join(tmp, "state"),
		DefaultPartSize: manifest.MinPartSize,
		SyncOnCommit:    true,
	}, telemetry.NewMetrics(), telemetry.NewLogger(io.Discard, "json", "error"))
	if err != nil {
		t.Fatal(err)
	}

	destPath := filepath.Join(tmp, "data", "empty.bin")
	m, err := eng.InitUpload("u1", "/empty.bin", destPath, manifest.MinPartSize, 0)
	if err != nil {
		t.Fatalf("InitUpload(0) failed: %v", err)
	}
	sz, _, err := eng.CompleteUpload(context.Background(), "u1", m.UploadID)
	if err != nil || sz != 0 {
		t.Fatalf("CompleteUpload(0) = (%d, %v), want (0, nil)", sz, err)
	}
	st, err := os.Stat(destPath)
	if err != nil || st.Size() != 0 {
		t.Fatalf("empty file stat = (%v, %v)", st, err)
	}
}

type failingAfterReader struct {
	data  []byte
	limit int
	pos   int
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if r.pos >= r.limit {
		return 0, io.ErrUnexpectedEOF
	}
	rem := r.limit - r.pos
	if len(p) > rem {
		p = p[:rem]
	}
	n := copy(p, r.data[r.pos:r.pos+len(p)])
	r.pos += n
	return n, nil
}

func TestEngineTransparentStreamUploadResumeAndAbort(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	destPath := filepath.Join(tmp, "data", "stream.bin")
	metrics := telemetry.NewMetrics()
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:          stateDir,
		DefaultPartSize:   manifest.MinPartSize, // 5 MiB
		UploadConcurrency: 4,
		SlabBufferBytes:   32 << 20,
		SpillToDisk:       true,
		SyncOnCommit:      true,
	}, metrics, telemetry.NewLogger(io.Discard, "json", "error"))
	if err != nil {
		t.Fatal(err)
	}

	total := int(12 << 20) // 12 MiB
	full := make([]byte, total)
	if _, err := rand.Read(full); err != nil {
		t.Fatal(err)
	}

	// Stream drops at 11 MiB (after two 5 MiB parts have been staged)
	_, err = eng.StreamUpload(context.Background(), "u1", "/stream.bin", destPath, 0, &failingAfterReader{
		data:  full,
		limit: 11 << 20,
	})
	if err == nil {
		t.Fatalf("expected StreamUpload error on mid-stream disconnect")
	}
	if _, statErr := os.Stat(destPath); !os.IsNotExist(statErr) {
		t.Fatalf("destination file must not exist after interrupted upload")
	}

	stReport, err := eng.Status("u1", "/stream.bin")
	if err != nil {
		t.Fatalf("Status after interrupted StreamUpload failed: %v", err)
	}
	if stReport.ContiguousOffset != 10<<20 {
		t.Fatalf("ContiguousOffset = %d, want %d", stReport.ContiguousOffset, 10<<20)
	}

	// Resume from REST 10 MiB
	written, err := eng.StreamUpload(context.Background(), "u1", "/stream.bin", destPath, 10<<20, bytes.NewReader(full[10<<20:]))
	if err != nil {
		t.Fatalf("resumed StreamUpload failed: %v", err)
	}
	if written != 2<<20 {
		t.Fatalf("resumed written = %d, want %d", written, 2<<20)
	}
	got, err := os.ReadFile(destPath)
	if err != nil || !bytes.Equal(got, full) {
		t.Fatalf("resumed destination file mismatch: err=%v len=%d", err, len(got))
	}

	// ABOR (context cancelled) during StreamUpload leaves zero staged folders
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, sErr := eng.StreamUpload(ctx, "u1", "/aborted.bin", filepath.Join(tmp, "data", "aborted.bin"), 0, pr)
		done <- sErr
	}()
	_, _ = pw.Write(full[:6<<20])
	cancel()
	_ = pw.CloseWithError(context.Canceled)
	if sErr := <-done; sErr == nil {
		t.Fatalf("expected cancelled StreamUpload error")
	}
	entries, _ := os.ReadDir(stateDir)
	if len(entries) != 0 {
		t.Fatalf("expected 0 orphan dirs in stateDir after ABOR, got %d", len(entries))
	}
	if metrics.Snapshot().MultipartAborts < 1 {
		t.Fatalf("expected MultipartAborts >= 1, got %d", metrics.Snapshot().MultipartAborts)
	}
}

type stopAfterWriter struct {
	limit int
	buf   bytes.Buffer
}

func (w *stopAfterWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		take := w.limit - w.buf.Len()
		if take > 0 {
			_, _ = w.buf.Write(p[:take])
		}
		return take, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func TestEngineStreamDownloadRingBuffer(t *testing.T) {
	tmp := t.TempDir()
	srcPath := filepath.Join(tmp, "big.bin")
	full := make([]byte, 18<<20)
	if _, err := rand.Read(full); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, full, 0o600); err != nil {
		t.Fatal(err)
	}

	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:            filepath.Join(tmp, "state"),
		DefaultPartSize:     manifest.MinPartSize, // 5 MiB
		DownloadConcurrency: 4,
		SlabBufferBytes:     15 << 20,
	}, telemetry.NewMetrics(), telemetry.NewLogger(io.Discard, "json", "error"))
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	rest := int64(3 << 20)
	n, err := eng.StreamDownload(context.Background(), srcPath, rest, &out)
	if err != nil {
		t.Fatalf("StreamDownload failed: %v", err)
	}
	if n != int64(len(full))-rest || !bytes.Equal(out.Bytes(), full[rest:]) {
		t.Fatalf("StreamDownload mismatch: n=%d len=%d", n, out.Len())
	}

	// Early close cancels worker goroutines cleanly without hanging
	early := &stopAfterWriter{limit: 6 << 20}
	_, err = eng.StreamDownload(context.Background(), srcPath, 0, early)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected ErrClosedPipe on early writer close, got %v", err)
	}
}

func TestEngineOrphanSweeperColdRecovery(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	destPath := filepath.Join(tmp, "data", "stale.bin")
	log := telemetry.NewLogger(io.Discard, "json", "error")

	eng1, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:        stateDir,
		DefaultPartSize: manifest.MinPartSize,
	}, telemetry.NewMetrics(), log)
	if err != nil {
		t.Fatal(err)
	}
	m, err := eng1.InitUpload("u1", "/stale.bin", destPath, manifest.MinPartSize, 10<<20)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate daemon restart over existing StateDir
	metrics2 := telemetry.NewMetrics()
	eng2, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:        stateDir,
		DefaultPartSize: manifest.MinPartSize,
	}, metrics2, log)
	if err != nil {
		t.Fatal(err)
	}

	future := time.Now().UTC().Add(25 * time.Hour)
	// dryRun = true logs/counts without deleting
	sweptDry, err := eng2.SweepOrphans(future, 24*time.Hour, true)
	if err != nil || sweptDry != 1 {
		t.Fatalf("SweepOrphans(dryRun=true) = (%d, %v), want (1, nil)", sweptDry, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, m.UploadID)); err != nil {
		t.Fatalf("dryRun must not delete staging dir: %v", err)
	}

	// dryRun = false deletes and increments MultipartAborts
	sweptReal, err := eng2.SweepOrphans(future, 24*time.Hour, false)
	if err != nil || sweptReal != 1 {
		t.Fatalf("SweepOrphans(dryRun=false) = (%d, %v), want (1, nil)", sweptReal, err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, m.UploadID)); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir removed after SweepOrphans")
	}
	if metrics2.Snapshot().MultipartAborts != 1 {
		t.Fatalf("MultipartAborts = %d, want 1", metrics2.Snapshot().MultipartAborts)
	}
}

func TestJailRootSymlinkAndDanglingSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()

	// 1. <root_dir>/<home_dir> itself is a symlink escaping root_dir
	nsDir := filepath.Join(base, "prod")
	if err := os.MkdirAll(nsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(nsDir, "escaped-prefix")); err != nil {
		t.Fatal(err)
	}
	if _, err := multipart.ResolveUserRoot(base, "prod/escaped-prefix"); !errors.Is(err, multipart.ErrPathEscape) {
		t.Fatalf("ResolveUserRoot should reject escaping prefix symlink, got err=%v", err)
	}

	// 2. Dangling symlink inside userRoot pointing outside userRoot
	uRoot, err := multipart.ResolveUserRoot(base, "prod/safe")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(uRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	danglingTarget := filepath.Join(outside, "does-not-exist-yet.bin")
	if err := os.Symlink(danglingTarget, filepath.Join(uRoot, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := multipart.ResolveUserPath(uRoot, "/", "dangling-link"); !errors.Is(err, multipart.ErrPathEscape) {
		t.Fatalf("ResolveUserPath should reject dangling outside symlink, got err=%v", err)
	}
}

func TestEngineValidatePartUpfront(t *testing.T) {
	tmp := t.TempDir()
	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:        filepath.Join(tmp, "state"),
		DefaultPartSize: manifest.MinPartSize,
		SlabBufferBytes: 15 << 20,
	}, telemetry.NewMetrics(), telemetry.NewLogger(io.Discard, "json", "error"))
	if err != nil {
		t.Fatal(err)
	}

	m, err := eng.InitUpload("alice", "/vid.mov", filepath.Join(tmp, "data/vid.mov"), manifest.MinPartSize, manifest.MinPartSize+100)
	if err != nil {
		t.Fatal(err)
	}

	if err := eng.ValidatePart("alice", m.UploadID, 1, manifest.MinPartSize); err != nil {
		t.Fatalf("ValidatePart valid part 1 failed: %v", err)
	}
	if err := eng.ValidatePart("bob", m.UploadID, 1, manifest.MinPartSize); err == nil {
		t.Fatalf("ValidatePart should reject wrong user")
	}
	if err := eng.ValidatePart("alice", "mp-unknown", 1, manifest.MinPartSize); err == nil {
		t.Fatalf("ValidatePart should reject unknown upload_id")
	}
	if err := eng.ValidatePart("alice", m.UploadID, 3, 100); err == nil {
		t.Fatalf("ValidatePart should reject out-of-range part_number")
	}
	if err := eng.ValidatePart("alice", m.UploadID, 2, 999); err == nil {
		t.Fatalf("ValidatePart should reject wrong expected_size")
	}
}
