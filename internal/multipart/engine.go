package multipart

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ftpfast/internal/manifest"
	"ftpfast/internal/telemetry"
)

var (
	ErrNoActiveUpload  = errors.New("no active multipart upload for path")
	ErrDigestMismatch  = errors.New("part digest or size mismatch")
	ErrIncompleteParts = errors.New("incomplete multipart upload parts")
	ErrInvalidOffset   = errors.New("invalid restart offset")
)

// EngineConfig configures the server-side local-filesystem multipart engine.
type EngineConfig struct {
	StateDir            string
	DefaultPartSize     int64
	UploadConcurrency   int
	DownloadConcurrency int
	SlabBufferBytes     int64
	SpillToDisk         bool
	SyncOnCommit        bool
}

type uploadSession struct {
	mu        sync.Mutex
	id        string
	dir       string
	manifest  *manifest.Manifest
	activeOps int
	nextOpID  uint64
	cancels   map[uint64]context.CancelFunc
	aborted   bool
}

func (s *uploadSession) beginOp(parent context.Context) (context.Context, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aborted {
		return nil, 0, ErrNoActiveUpload
	}
	ctx, cancel := context.WithCancel(parent)
	s.nextOpID++
	opID := s.nextOpID
	if s.cancels == nil {
		s.cancels = make(map[uint64]context.CancelFunc)
	}
	s.cancels[opID] = cancel
	s.activeOps++
	return ctx, opID, nil
}

func (s *uploadSession) endOp(opID uint64) {
	s.mu.Lock()
	if cancel, ok := s.cancels[opID]; ok {
		cancel()
		delete(s.cancels, opID)
	}
	if s.activeOps > 0 {
		s.activeOps--
	}
	s.mu.Unlock()
}

func (s *uploadSession) cancelAllLocked() {
	s.aborted = true
	for id, cancel := range s.cancels {
		cancel()
		delete(s.cancels, id)
	}
}

// Engine coordinates server-side staged multipart uploads, single-stream STOR/REST staging,
// concurrent range downloads, and background orphan cleanup.
type Engine struct {
	cfg           EngineConfig
	metrics       *telemetry.Metrics
	log           *telemetry.Logger
	globalSlabSem chan struct{}

	mu    sync.Mutex
	byID  map[string]*uploadSession
	byKey map[string]*uploadSession // user + "\x00" + virtualPath -> session
}

// NewEngine initializes the staging directory and recovers any pre-existing upload manifests on disk.
func NewEngine(cfg EngineConfig, m *telemetry.Metrics, log *telemetry.Logger) (*Engine, error) {
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, fmt.Errorf("multipart StateDir is required")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir state_dir %s: %w", cfg.StateDir, err)
	}
	cfg.DefaultPartSize = manifest.ClampPartSize(cfg.DefaultPartSize)
	if cfg.UploadConcurrency <= 0 {
		cfg.UploadConcurrency = 16
	}
	if cfg.DownloadConcurrency <= 0 {
		cfg.DownloadConcurrency = 16
	}
	if cfg.SlabBufferBytes <= 0 {
		cfg.SlabBufferBytes = 512 << 20
	}
	if m == nil {
		m = telemetry.NewMetrics()
	}
	if log == nil {
		log = telemetry.NewLogger(io.Discard, "json", "error")
	}

	globalSlots := max(int(cfg.SlabBufferBytes/cfg.DefaultPartSize), 2)
	e := &Engine{
		cfg:           cfg,
		metrics:       m,
		log:           log,
		globalSlabSem: make(chan struct{}, globalSlots),
		byID:          make(map[string]*uploadSession),
		byKey:         make(map[string]*uploadSession),
	}
	m.SetActiveUploadsFunc(e.ActiveUploadsCount)

	if err := e.recoverExisting(); err != nil {
		return nil, err
	}
	return e, nil
}

func pathKey(user, virtualPath string) string {
	return user + "\x00" + virtualPath
}

func (e *Engine) recoverExisting() error {
	entries, err := os.ReadDir(e.cfg.StateDir)
	if err != nil {
		return fmt.Errorf("scan state_dir: %w", err)
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(e.cfg.StateDir, ent.Name())
		mPath := filepath.Join(dir, "manifest.json")
		mf, err := manifest.LoadManifest(mPath)
		if err != nil {
			continue
		}
		sess := &uploadSession{
			id:       mf.UploadID,
			dir:      dir,
			manifest: mf,
			cancels:  make(map[uint64]context.CancelFunc),
		}
		e.byID[mf.UploadID] = sess
		if mf.User != "" && mf.RemotePath != "" {
			e.byKey[pathKey(mf.User, mf.RemotePath)] = sess
		}
	}
	return nil
}

// ResolvePath resolves and validates a user's virtual path inside <rootDir>/<home_dir>.
func (e *Engine) ResolvePath(rootDir, homeDir, cwd, arg string) (string, string, string, error) {
	uRoot, err := ResolveUserRoot(rootDir, homeDir)
	if err != nil {
		return "", "", "", err
	}
	vPath, fsPath, err := ResolveUserPath(uRoot, cwd, arg)
	if err != nil {
		return "", "", "", err
	}
	return uRoot, vPath, fsPath, nil
}

// ActiveUploadsCount returns the number of currently tracked multipart uploads.
func (e *Engine) ActiveUploadsCount() int {
	e.mu.Lock()
	n := len(e.byID)
	e.mu.Unlock()
	return n
}

func cloneManifest(m *manifest.Manifest) *manifest.Manifest {
	cp := *m
	cp.Parts = make([]manifest.PartRecord, len(m.Parts))
	copy(cp.Parts, m.Parts)
	return &cp
}

// InitUpload creates (or idempotently reuses when partSize & totalSize match) a staged multipart session.
func (e *Engine) InitUpload(user, virtualPath, destFSPath string, partSize, totalSize int64) (*manifest.Manifest, error) {
	if totalSize < 0 {
		return nil, fmt.Errorf("invalid total_size %d", totalSize)
	}
	if partSize <= 0 {
		partSize = e.cfg.DefaultPartSize
	} else {
		partSize = manifest.ClampPartSize(partSize)
	}

	key := pathKey(user, virtualPath)
	e.mu.Lock()
	if existing, ok := e.byKey[key]; ok {
		existing.mu.Lock()
		if !existing.aborted && !existing.manifest.StreamMode &&
			existing.manifest.PartSize == partSize && existing.manifest.TotalSize == totalSize {
			existing.manifest.UpdatedAt = time.Now().UTC()
			_ = manifest.SaveAtomic(filepath.Join(existing.dir, "manifest.json"), existing.manifest)
			cp := cloneManifest(existing.manifest)
			existing.mu.Unlock()
			e.mu.Unlock()
			return cp, nil
		}
		existing.cancelAllLocked()
		oldDir := existing.dir
		oldID := existing.id
		existing.mu.Unlock()
		delete(e.byKey, key)
		delete(e.byID, oldID)
		_ = os.RemoveAll(oldDir)
	}

	uploadID, err := manifest.NewUploadID()
	if err != nil {
		e.mu.Unlock()
		return nil, err
	}
	dir := filepath.Join(e.cfg.StateDir, uploadID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("mkdir staging %s: %w", dir, err)
	}

	mf := &manifest.Manifest{
		UploadID:   uploadID,
		RemotePath: virtualPath,
		TotalSize:  totalSize,
		PartSize:   partSize,
		Parts:      manifest.PlanParts(totalSize, partSize),
		UpdatedAt:  time.Now().UTC(),
		User:       user,
		DestFSPath: destFSPath,
	}
	if err := manifest.SaveAtomic(filepath.Join(dir, "manifest.json"), mf); err != nil {
		_ = os.RemoveAll(dir)
		e.mu.Unlock()
		return nil, err
	}

	sess := &uploadSession{
		id:       uploadID,
		dir:      dir,
		manifest: mf,
		cancels:  make(map[uint64]context.CancelFunc),
	}
	e.byID[uploadID] = sess
	e.byKey[key] = sess
	cp := cloneManifest(mf)
	e.mu.Unlock()
	return cp, nil
}

func partFilename(dir string, partNum int) string {
	return filepath.Join(dir, fmt.Sprintf("part.%06d", partNum))
}

// ValidatePart checks upfront (before opening a data stream) that uploadID is active for user
// and that partNum and expectedSize match the upload's planned part layout.
func (e *Engine) ValidatePart(user, uploadID string, partNum int, expectedSize int64) error {
	e.mu.Lock()
	sess, ok := e.byID[uploadID]
	e.mu.Unlock()
	if !ok {
		return ErrNoActiveUpload
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.aborted || sess.manifest.StreamMode || sess.manifest.User != user {
		return ErrNoActiveUpload
	}
	if partNum < 1 || partNum > len(sess.manifest.Parts) {
		return fmt.Errorf("%w: invalid part_number %d", ErrDigestMismatch, partNum)
	}
	want := sess.manifest.Parts[partNum-1].Size
	if expectedSize != want {
		return fmt.Errorf("%w: expected part size %d, got %d", ErrDigestMismatch, want, expectedSize)
	}
	return nil
}

// WritePart streams a single numbered part into staging, verifies exact size and SHA-256, and updates the manifest.
func (e *Engine) WritePart(ctx context.Context, user, uploadID string, partNum int, expectedSize int64, expectedSHA256Hex string, r io.Reader) (manifest.PartRecord, error) {
	e.mu.Lock()
	sess, ok := e.byID[uploadID]
	e.mu.Unlock()
	if !ok {
		return manifest.PartRecord{}, ErrNoActiveUpload
	}

	sess.mu.Lock()
	if sess.aborted || sess.manifest.User != user {
		sess.mu.Unlock()
		return manifest.PartRecord{}, ErrNoActiveUpload
	}
	if partNum < 1 || partNum > len(sess.manifest.Parts) {
		sess.mu.Unlock()
		return manifest.PartRecord{}, fmt.Errorf("invalid part_number %d (total parts %d)", partNum, len(sess.manifest.Parts))
	}
	expectedRec := sess.manifest.Parts[partNum-1]
	if expectedSize != expectedRec.Size {
		sess.mu.Unlock()
		return manifest.PartRecord{}, fmt.Errorf("%w: expected part size %d, got %d", ErrDigestMismatch, expectedRec.Size, expectedSize)
	}
	dir := sess.dir
	sess.mu.Unlock()

	opCtx, opID, err := sess.beginOp(ctx)
	if err != nil {
		return manifest.PartRecord{}, err
	}
	defer sess.endOp(opID)

	tmpFile, err := os.CreateTemp(dir, fmt.Sprintf(".part.%06d.tmp-*", partNum))
	if err != nil {
		return manifest.PartRecord{}, fmt.Errorf("create part temp: %w", err)
	}
	tmpName := tmpFile.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	written, copyErr := copyWithContext(opCtx, io.MultiWriter(tmpFile, h), io.LimitReader(r, expectedSize+1))
	closeErr := tmpFile.Close()
	if copyErr != nil {
		return manifest.PartRecord{}, copyErr
	}
	if closeErr != nil {
		return manifest.PartRecord{}, closeErr
	}
	if err := opCtx.Err(); err != nil {
		return manifest.PartRecord{}, err
	}
	if written != expectedSize {
		return manifest.PartRecord{}, fmt.Errorf("%w: wrote %d bytes, expected %d", ErrDigestMismatch, written, expectedSize)
	}

	gotHex := hex.EncodeToString(h.Sum(nil))
	wantHex := manifest.StripDigestPrefix(expectedSHA256Hex)
	if wantHex != "" && !strings.EqualFold(gotHex, wantHex) {
		return manifest.PartRecord{}, fmt.Errorf("%w: sha256 %s != %s", ErrDigestMismatch, gotHex, wantHex)
	}

	finalPartPath := partFilename(dir, partNum)
	if err := os.Rename(tmpName, finalPartPath); err != nil {
		return manifest.PartRecord{}, fmt.Errorf("commit part %d: %w", partNum, err)
	}
	keepTmp = true

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.aborted {
		_ = os.Remove(finalPartPath)
		return manifest.PartRecord{}, ErrNoActiveUpload
	}
	rec := sess.manifest.Parts[partNum-1]
	rec.Digest = manifest.FormatDigest(gotHex)
	rec.Uploaded = true
	sess.manifest.Parts[partNum-1] = rec
	sess.manifest.UpdatedAt = time.Now().UTC()
	if err := manifest.SaveAtomic(filepath.Join(dir, "manifest.json"), sess.manifest); err != nil {
		return manifest.PartRecord{}, err
	}

	e.metrics.AddPartsUploaded(1)
	e.metrics.AddBytesTransferred("upload", uint64(written))
	return rec, nil
}

// CompleteUpload verifies all parts in sorted order, assembles them into a hidden temp file
// inside filepath.Dir(destFSPath), optionally fsyncs, atomically renames onto destFSPath, and cleans staging.
func (e *Engine) CompleteUpload(ctx context.Context, user, uploadID string) (int64, string, error) {
	e.mu.Lock()
	sess, ok := e.byID[uploadID]
	e.mu.Unlock()
	if !ok {
		return 0, "", ErrNoActiveUpload
	}

	opCtx, opID, err := sess.beginOp(ctx)
	if err != nil {
		return 0, "", err
	}
	defer sess.endOp(opID)

	sess.mu.Lock()
	if sess.aborted || sess.manifest.User != user {
		sess.mu.Unlock()
		return 0, "", ErrNoActiveUpload
	}
	parts := make([]manifest.PartRecord, len(sess.manifest.Parts))
	copy(parts, sess.manifest.Parts)
	totalSize := sess.manifest.TotalSize
	destFSPath := sess.manifest.DestFSPath
	virtualPath := sess.manifest.RemotePath
	dir := sess.dir
	sess.mu.Unlock()

	sort.Slice(parts, func(i, j int) bool {
		return parts[i].PartNumber < parts[j].PartNumber
	})

	var sumSize int64
	for i, p := range parts {
		if p.PartNumber != i+1 || !p.Uploaded {
			return 0, "", fmt.Errorf("%w: missing part %d", ErrIncompleteParts, i+1)
		}
		sumSize += p.Size
	}
	if sumSize != totalSize {
		return 0, "", fmt.Errorf("%w: parts sum %d != total_size %d", ErrIncompleteParts, sumSize, totalSize)
	}

	finalHex, err := e.assembleAndAtomicCommit(opCtx, dir, uploadID, destFSPath, parts)
	if err != nil {
		return 0, "", err
	}

	e.removeSession(user, virtualPath, uploadID, dir)
	return totalSize, finalHex, nil
}

func (e *Engine) assembleAndAtomicCommit(ctx context.Context, stageDir, uploadID, destFSPath string, parts []manifest.PartRecord) (string, error) {
	destDir := filepath.Dir(destFSPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir dest dir %s: %w", destDir, err)
	}
	tmpOut, err := os.CreateTemp(destDir, ".ftpfast-commit-"+uploadID+"-*")
	if err != nil {
		return "", fmt.Errorf("create commit temp: %w", err)
	}
	tmpName := tmpOut.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	overallHash := sha256.New()
	outW := io.MultiWriter(tmpOut, overallHash)
	for _, p := range parts {
		if err := ctx.Err(); err != nil {
			_ = tmpOut.Close()
			return "", err
		}
		pf, err := os.Open(partFilename(stageDir, p.PartNumber))
		if err != nil {
			_ = tmpOut.Close()
			return "", fmt.Errorf("open part %d: %w", p.PartNumber, err)
		}
		n, copyErr := copyWithContext(ctx, outW, pf)
		_ = pf.Close()
		if copyErr != nil {
			_ = tmpOut.Close()
			return "", copyErr
		}
		if n != p.Size {
			_ = tmpOut.Close()
			return "", fmt.Errorf("%w: staged part %d length %d != %d", ErrIncompleteParts, p.PartNumber, n, p.Size)
		}
	}

	if e.cfg.SyncOnCommit {
		if err := tmpOut.Sync(); err != nil {
			_ = tmpOut.Close()
			return "", fmt.Errorf("fsync commit file: %w", err)
		}
	}
	if err := tmpOut.Close(); err != nil {
		return "", fmt.Errorf("close commit file: %w", err)
	}
	if err := os.Rename(tmpName, destFSPath); err != nil {
		return "", fmt.Errorf("atomic rename -> %s: %w", destFSPath, err)
	}
	committed = true
	return hex.EncodeToString(overallHash.Sum(nil)), nil
}

func (e *Engine) removeSession(user, virtualPath, uploadID, dir string) {
	e.mu.Lock()
	if cur, ok := e.byID[uploadID]; ok {
		cur.mu.Lock()
		cur.aborted = true
		cur.mu.Unlock()
		delete(e.byID, uploadID)
	}
	key := pathKey(user, virtualPath)
	if cur, ok := e.byKey[key]; ok && cur.id == uploadID {
		delete(e.byKey, key)
	}
	e.mu.Unlock()
	_ = os.RemoveAll(dir)
}

type slabTask struct {
	partNum int
	offset  int64
	data    []byte
}

// StreamUpload handles standard FTP STOR (with optional REST <restOffset>) by coalescing the incoming
// stream into partSize slabs dispatched across UploadConcurrency workers, staging parts under StateDir,
// and atomically committing on clean EOF (or purging immediately on ABOR / context cancellation).
func (e *Engine) StreamUpload(ctx context.Context, user, virtualPath, destFSPath string, restOffset int64, r io.Reader) (int64, error) {
	if restOffset < 0 {
		return 0, ErrInvalidOffset
	}
	partSize := e.cfg.DefaultPartSize
	sess, prefixBytes, startPartNum, err := e.prepareStreamSession(ctx, user, virtualPath, destFSPath, restOffset, partSize)
	if err != nil {
		return 0, err
	}

	opCtx, opID, err := sess.beginOp(ctx)
	if err != nil {
		return 0, err
	}
	defer sess.endOp(opID)

	maxInFlight := max(int(e.cfg.SlabBufferBytes/partSize), 2)
	workers := max(min(e.cfg.UploadConcurrency, maxInFlight), 1)

	sem := make(chan struct{}, maxInFlight)
	tasks := make(chan slabTask, workers)
	var wg sync.WaitGroup
	var workerErrOnce sync.Once
	var workerErr error

	writeSlab := func(task slabTask) error {
		sum := sha256.Sum256(task.data)
		hexSum := hex.EncodeToString(sum[:])
		pPath := partFilename(sess.dir, task.partNum)
		tmp, err := os.CreateTemp(sess.dir, fmt.Sprintf(".slab.%06d.tmp-*", task.partNum))
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(task.data); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, pPath); err != nil {
			_ = os.Remove(tmpName)
			return err
		}

		rec := manifest.PartRecord{
			PartNumber: task.partNum,
			Offset:     task.offset,
			Size:       int64(len(task.data)),
			Digest:     manifest.FormatDigest(hexSum),
			Uploaded:   true,
		}
		sess.mu.Lock()
		if sess.aborted {
			sess.mu.Unlock()
			_ = os.Remove(pPath)
			return ErrNoActiveUpload
		}
		for len(sess.manifest.Parts) < task.partNum {
			sess.manifest.Parts = append(sess.manifest.Parts, manifest.PartRecord{PartNumber: len(sess.manifest.Parts) + 1})
		}
		sess.manifest.Parts[task.partNum-1] = rec
		sess.manifest.UpdatedAt = time.Now().UTC()
		saveErr := manifest.SaveAtomic(filepath.Join(sess.dir, "manifest.json"), sess.manifest)
		sess.mu.Unlock()
		if saveErr != nil {
			return saveErr
		}
		e.metrics.AddPartsUploaded(1)
		return nil
	}

	for range workers {
		wg.Go(func() {
			for task := range tasks {
				err := writeSlab(task)
				<-e.globalSlabSem
				<-sem
				if err != nil {
					workerErrOnce.Do(func() { workerErr = err })
				}
			}
		})
	}

	var streamBytes int64
	partNum := startPartNum
	partOffset := int64(partNum-1) * partSize
	var readErr error

	acquireUploadSlot := func() bool {
		select {
		case sem <- struct{}{}:
		case <-opCtx.Done():
			readErr = opCtx.Err()
			return false
		}
		select {
		case e.globalSlabSem <- struct{}{}:
			return true
		case <-opCtx.Done():
			<-sem
			readErr = opCtx.Err()
			return false
		}
	}

	buf := make([]byte, partSize)
	filled := copy(buf, prefixBytes)

	for {
		if err := opCtx.Err(); err != nil {
			readErr = err
			break
		}
		n, rErr := r.Read(buf[filled:])
		if n > 0 {
			filled += n
			streamBytes += int64(n)
			e.metrics.AddBytesTransferred("upload", uint64(n))
		}
		if filled == int(partSize) {
			if !acquireUploadSlot() {
				break
			}
			tasks <- slabTask{
				partNum: partNum,
				offset:  partOffset,
				data:    buf[:filled],
			}
			partNum++
			partOffset += partSize
			filled = 0
			buf = make([]byte, partSize)
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if filled > 0 {
					if acquireUploadSlot() {
						tasks <- slabTask{
							partNum: partNum,
							offset:  partOffset,
							data:    buf[:filled],
						}
						partNum++
						partOffset += int64(filled)
						filled = 0
					}
				}
			} else {
				readErr = rErr
			}
			break
		}
	}

	close(tasks)
	wg.Wait()

	// Check if ABOR / context cancellation occurred -> purge immediately with zero orphans!
	if ctx.Err() != nil || errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
		_, _ = e.Abort(user, virtualPath)
		if readErr != nil {
			return streamBytes, readErr
		}
		return streamBytes, ctx.Err()
	}

	if readErr != nil {
		return streamBytes, readErr
	}
	if workerErr != nil {
		return streamBytes, workerErr
	}

	totalSize := restOffset + streamBytes
	sess.mu.Lock()
	if sess.aborted {
		sess.mu.Unlock()
		return streamBytes, ErrNoActiveUpload
	}
	var finalParts []manifest.PartRecord
	for _, p := range sess.manifest.Parts {
		if p.Uploaded && p.Size > 0 {
			finalParts = append(finalParts, p)
		}
	}
	sort.Slice(finalParts, func(i, j int) bool {
		return finalParts[i].PartNumber < finalParts[j].PartNumber
	})
	sess.manifest.TotalSize = totalSize
	sess.manifest.Parts = finalParts
	dir := sess.dir
	uploadID := sess.id
	sess.mu.Unlock()

	var verifySum int64
	for i, p := range finalParts {
		if p.PartNumber != i+1 {
			return streamBytes, fmt.Errorf("%w: missing slab %d", ErrIncompleteParts, i+1)
		}
		verifySum += p.Size
	}
	if verifySum != totalSize {
		return streamBytes, fmt.Errorf("%w: slab sum %d != %d", ErrIncompleteParts, verifySum, totalSize)
	}

	if _, err := e.assembleAndAtomicCommit(opCtx, dir, uploadID, destFSPath, finalParts); err != nil {
		return streamBytes, err
	}
	e.removeSession(user, virtualPath, uploadID, dir)
	return streamBytes, nil
}

func (e *Engine) prepareStreamSession(ctx context.Context, user, virtualPath, destFSPath string, restOffset, partSize int64) (*uploadSession, []byte, int, error) {
	key := pathKey(user, virtualPath)
	if restOffset == 0 {
		var oldDir string
		e.mu.Lock()
		if existing, ok := e.byKey[key]; ok {
			existing.mu.Lock()
			existing.cancelAllLocked()
			oldDir = existing.dir
			oldID := existing.id
			existing.mu.Unlock()
			delete(e.byKey, key)
			delete(e.byID, oldID)
		}
		sess, err := e.createStreamSessionLocked(user, virtualPath, destFSPath, partSize)
		e.mu.Unlock()
		if oldDir != "" {
			_ = os.RemoveAll(oldDir)
		}
		return sess, nil, 1, err
	}

	// restOffset > 0: reconcile against active stream-mode staged session outside global e.mu I/O
	e.mu.Lock()
	existing, hasExisting := e.byKey[key]
	e.mu.Unlock()

	if hasExisting {
		existing.mu.Lock()
		contig := existing.manifest.ContiguousOffset()
		sPartSize := existing.manifest.PartSize
		if !existing.aborted && existing.manifest.StreamMode && contig >= restOffset && sPartSize == partSize {
			fullParts := int(restOffset / partSize)
			rem := restOffset % partSize
			var prefix []byte
			if rem > 0 {
				boundaryFile := partFilename(existing.dir, fullParts+1)
				bData, err := readPrefix(boundaryFile, rem)
				if err != nil {
					existing.mu.Unlock()
					return nil, nil, 0, err
				}
				prefix = bData
			}
			var kept []manifest.PartRecord
			for _, p := range existing.manifest.Parts {
				if p.PartNumber <= fullParts && p.Uploaded {
					kept = append(kept, p)
				} else if p.PartNumber > fullParts {
					_ = os.Remove(partFilename(existing.dir, p.PartNumber))
				}
			}
			existing.manifest.Parts = kept
			existing.manifest.UpdatedAt = time.Now().UTC()
			saveErr := manifest.SaveAtomic(filepath.Join(existing.dir, "manifest.json"), existing.manifest)
			existing.mu.Unlock()
			if saveErr != nil {
				return nil, nil, 0, saveErr
			}
			return existing, prefix, fullParts + 1, nil
		}
		existing.mu.Unlock()
	}

	// Otherwise check if an already-committed file exists on disk with size >= restOffset
	st, statErr := os.Stat(destFSPath)
	if statErr != nil || st.Size() < restOffset {
		return nil, nil, 0, fmt.Errorf("%w: offset %d exceeds staged/existing data", ErrInvalidOffset, restOffset)
	}
	e.mu.Lock()
	sess, err := e.createStreamSessionLocked(user, virtualPath, destFSPath, partSize)
	e.mu.Unlock()
	if err != nil {
		return nil, nil, 0, err
	}

	// Copy [0, restOffset) from existing destination file into staged full parts + boundary prefix
	srcF, err := os.Open(destFSPath)
	if err != nil {
		e.removeSession(user, virtualPath, sess.id, sess.dir)
		return nil, nil, 0, err
	}
	defer srcF.Close()

	fullParts := int(restOffset / partSize)
	for pn := 1; pn <= fullParts; pn++ {
		if err := ctx.Err(); err != nil {
			e.removeSession(user, virtualPath, sess.id, sess.dir)
			return nil, nil, 0, err
		}
		chunk := make([]byte, partSize)
		if _, err := io.ReadFull(srcF, chunk); err != nil {
			e.removeSession(user, virtualPath, sess.id, sess.dir)
			return nil, nil, 0, err
		}
		sum := sha256.Sum256(chunk)
		pPath := partFilename(sess.dir, pn)
		if err := os.WriteFile(pPath, chunk, 0o600); err != nil {
			e.removeSession(user, virtualPath, sess.id, sess.dir)
			return nil, nil, 0, err
		}
		sess.manifest.Parts = append(sess.manifest.Parts, manifest.PartRecord{
			PartNumber: pn,
			Offset:     int64(pn-1) * partSize,
			Size:       partSize,
			Digest:     manifest.FormatDigest(hex.EncodeToString(sum[:])),
			Uploaded:   true,
		})
	}
	_ = manifest.SaveAtomic(filepath.Join(sess.dir, "manifest.json"), sess.manifest)

	rem := restOffset % partSize
	var prefix []byte
	if rem > 0 {
		prefix = make([]byte, rem)
		if _, err := io.ReadFull(srcF, prefix); err != nil {
			e.removeSession(user, virtualPath, sess.id, sess.dir)
			return nil, nil, 0, err
		}
	}
	return sess, prefix, fullParts + 1, nil
}

func (e *Engine) createStreamSessionLocked(user, virtualPath, destFSPath string, partSize int64) (*uploadSession, error) {
	uploadID, err := manifest.NewUploadID()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(e.cfg.StateDir, uploadID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	mf := &manifest.Manifest{
		UploadID:   uploadID,
		RemotePath: virtualPath,
		PartSize:   partSize,
		Parts:      []manifest.PartRecord{},
		UpdatedAt:  time.Now().UTC(),
		User:       user,
		DestFSPath: destFSPath,
		StreamMode: true,
	}
	if err := manifest.SaveAtomic(filepath.Join(dir, "manifest.json"), mf); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	sess := &uploadSession{
		id:       uploadID,
		dir:      dir,
		manifest: mf,
		cancels:  make(map[uint64]context.CancelFunc),
	}
	e.byID[uploadID] = sess
	e.byKey[pathKey(user, virtualPath)] = sess
	return sess, nil
}

func readPrefix(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// Status returns a snapshot of the active multipart upload for (user, virtualPath).
func (e *Engine) Status(user, virtualPath string) (*manifest.StatusReport, error) {
	e.mu.Lock()
	sess, ok := e.byKey[pathKey(user, virtualPath)]
	e.mu.Unlock()
	if !ok {
		return nil, ErrNoActiveUpload
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.aborted {
		return nil, ErrNoActiveUpload
	}
	partsCopy := make([]manifest.PartRecord, len(sess.manifest.Parts))
	copy(partsCopy, sess.manifest.Parts)
	return &manifest.StatusReport{
		UploadID:         sess.manifest.UploadID,
		RemotePath:       sess.manifest.RemotePath,
		TotalSize:        sess.manifest.TotalSize,
		PartSize:         sess.manifest.PartSize,
		CompletedParts:   sess.manifest.CompletedPartNumbers(),
		ContiguousOffset: sess.manifest.ContiguousOffset(),
		Parts:            partsCopy,
	}, nil
}

// Abort cancels in-flight transfers for virtualPathOrID, removes staged files, and increments abort metrics.
func (e *Engine) Abort(user, virtualPathOrID string) (string, error) {
	e.mu.Lock()
	sess, ok := e.byKey[pathKey(user, virtualPathOrID)]
	if !ok {
		if byID, idOK := e.byID[strings.TrimPrefix(virtualPathOrID, "upload_id=")]; idOK {
			sess = byID
			ok = true
		}
	}
	if !ok {
		e.mu.Unlock()
		return "", ErrNoActiveUpload
	}

	sess.mu.Lock()
	if sess.manifest.User != "" && sess.manifest.User != user {
		sess.mu.Unlock()
		e.mu.Unlock()
		return "", ErrNoActiveUpload
	}
	sess.cancelAllLocked()
	uploadID := sess.id
	vPath := sess.manifest.RemotePath
	dir := sess.dir
	sess.mu.Unlock()

	delete(e.byID, uploadID)
	delete(e.byKey, pathKey(user, vPath))
	e.mu.Unlock()

	_ = os.RemoveAll(dir)
	e.metrics.AddMultipartAborts(1)
	return uploadID, nil
}

type downloadChunkResult struct {
	idx  int
	data []byte
	err  error
}

// StreamDownload splits [restOffset, total-1] into DefaultPartSize byte ranges, fetches them
// concurrently across DownloadConcurrency workers using os.File.ReadAt, and writes contiguous
// bytes in order through a bounded reassembly ring buffer.
func (e *Engine) StreamDownload(ctx context.Context, fsPath string, restOffset int64, w io.Writer) (int64, error) {
	if restOffset < 0 {
		return 0, ErrInvalidOffset
	}
	f, err := os.Open(fsPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if st.IsDir() {
		return 0, fmt.Errorf("cannot RETR directory")
	}
	total := st.Size()
	if restOffset > total {
		return 0, fmt.Errorf("%w: offset %d > file size %d", ErrInvalidOffset, restOffset, total)
	}
	if restOffset == total {
		return 0, nil
	}

	partSize := e.cfg.DefaultPartSize
	remTotal := total - restOffset
	numChunks := int((remTotal + partSize - 1) / partSize)

	window := max(int(e.cfg.SlabBufferBytes/partSize), 2)
	workers := max(min(min(e.cfg.DownloadConcurrency, numChunks), window), 1)

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Ordered window gate: chunk idx is only scheduled once idx < nextToWrite + window,
	// guaranteeing bounded memory and preventing head-of-line buffer starvation.
	jobs := make(chan int, window)
	results := make(chan downloadChunkResult, window)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for idx := range jobs {
				if err := dlCtx.Err(); err != nil {
					return
				}
				off := restOffset + int64(idx)*partSize
				sz := min(partSize, total-off)
				buf := make([]byte, sz)
				n, rErr := readAtFull(f, buf, off)
				if rErr != nil {
					select {
					case results <- downloadChunkResult{idx: idx, err: rErr}:
					case <-dlCtx.Done():
					}
					return
				}
				select {
				case results <- downloadChunkResult{idx: idx, data: buf[:n]}:
				case <-dlCtx.Done():
					return
				}
			}
		})
	}

	scheduled := 0
	for scheduled < numChunks && scheduled < window {
		jobs <- scheduled
		scheduled++
	}
	if scheduled == numChunks {
		close(jobs)
	}

	ring := make(map[int][]byte, window)
	nextToWrite := 0
	var totalWritten int64
	var writeErr error

	for nextToWrite < numChunks {
		select {
		case <-dlCtx.Done():
			writeErr = dlCtx.Err()
		case res := <-results:
			if res.err != nil {
				writeErr = res.err
				break
			}
			ring[res.idx] = res.data
			for {
				chunk, ready := ring[nextToWrite]
				if !ready {
					break
				}
				delete(ring, nextToWrite)
				n, wErr := writeWithContext(dlCtx, w, chunk)
				if n > 0 {
					totalWritten += int64(n)
					e.metrics.AddBytesTransferred("download", uint64(n))
				}
				if wErr != nil {
					writeErr = wErr
					break
				}
				nextToWrite++
				if scheduled < numChunks {
					jobs <- scheduled
					scheduled++
					if scheduled == numChunks {
						close(jobs)
					}
				}
			}
		}
		if writeErr != nil {
			break
		}
	}

	cancel()
	if scheduled < numChunks {
		close(jobs)
	}
	wg.Wait()
	return totalWritten, writeErr
}

func readAtFull(f *os.File, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := f.ReadAt(buf[total:], off+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) && total == len(buf) {
				return total, nil
			}
			return total, err
		}
	}
	return total, nil
}

// SweepOrphans aborts any inactive staged multipart upload whose UpdatedAt is older than maxAge.
func (e *Engine) SweepOrphans(now time.Time, maxAge time.Duration, dryRun bool) (int, error) {
	type candidate struct {
		sess *uploadSession
		id   string
		user string
		path string
		dir  string
		age  time.Duration
	}

	e.mu.Lock()
	var list []candidate
	for _, sess := range e.byID {
		sess.mu.Lock()
		age := now.Sub(sess.manifest.UpdatedAt)
		if !sess.aborted && sess.activeOps == 0 && age >= maxAge {
			list = append(list, candidate{
				sess: sess,
				id:   sess.id,
				user: sess.manifest.User,
				path: sess.manifest.RemotePath,
				dir:  sess.dir,
				age:  age,
			})
		}
		sess.mu.Unlock()
	}
	e.mu.Unlock()

	swept := 0
	for _, c := range list {
		if dryRun {
			e.log.Info("orphan multipart upload detected (dry_run)", "upload_id", c.id, "path", c.path, "age", c.age.String())
			swept++
			continue
		}
		e.mu.Lock()
		c.sess.mu.Lock()
		if c.sess.aborted || c.sess.activeOps > 0 {
			c.sess.mu.Unlock()
			e.mu.Unlock()
			continue
		}
		c.sess.cancelAllLocked()
		c.sess.mu.Unlock()
		delete(e.byID, c.id)
		if cur, ok := e.byKey[pathKey(c.user, c.path)]; ok && cur.id == c.id {
			delete(e.byKey, pathKey(c.user, c.path))
		}
		e.mu.Unlock()

		_ = os.RemoveAll(c.dir)
		e.metrics.AddMultipartAborts(1)
		e.log.Info("swept orphaned multipart upload", "upload_id", c.id, "path", c.path, "age", c.age.String())
		swept++
	}
	return swept, nil
}

// StartSweeper launches a background goroutine running SweepOrphans every interval until ctx is cancelled.
func (e *Engine) StartSweeper(ctx context.Context, interval, maxAge time.Duration, dryRun bool) {
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if _, err := e.SweepOrphans(now.UTC(), maxAge, dryRun); err != nil {
					e.log.Error("orphan sweeper error", "err", err)
				}
			}
		}
	}()
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 64*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, rErr := src.Read(buf)
		if nr > 0 {
			nw, wErr := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
			}
			if wErr != nil {
				return written, wErr
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return written, nil
			}
			return written, rErr
		}
	}
}

func writeWithContext(ctx context.Context, dst io.Writer, data []byte) (int, error) {
	total := 0
	const step = 64 * 1024
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		chunk := min(len(data), step)
		n, err := dst.Write(data[:chunk])
		total += n
		if err != nil {
			return total, err
		}
		data = data[n:]
	}
	return total, nil
}
