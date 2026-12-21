package manifest

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ResumeEntry indexes an incomplete client upload or download inside resume.db.
type ResumeEntry struct {
	UploadID      string    `json:"upload_id"`
	Direction     string    `json:"direction"` // "upload" or "download"
	Profile       string    `json:"profile"`
	RemotePath    string    `json:"remote_path"`
	LocalPath     string    `json:"local_path"`
	ManifestPath  string    `json:"manifest_path"`
	TotalSize     int64     `json:"total_size"`
	PartSize      int64     `json:"part_size"`
	RemoteModTime string    `json:"remote_mod_time,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type resumeDBFile struct {
	Version   int                    `json:"version"`
	Transfers map[string]ResumeEntry `json:"transfers"`
}

// ResumeDB manages persistent client transfer resume metadata at dbPath + manifestDir
// with cross-process advisory file locking and reload-merge on mutation.
type ResumeDB struct {
	mu          sync.Mutex
	dbPath      string
	lockPath    string
	manifestDir string
	entries     map[string]ResumeEntry
}

// OpenResumeDB loads (or initializes if not yet existing) the atomic JSON resume database.
func OpenResumeDB(dbPath, manifestDir string) (*ResumeDB, error) {
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir manifest_dir %s: %w", manifestDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir db_path parent %s: %w", dbPath, err)
	}

	db := &ResumeDB{
		dbPath:      dbPath,
		lockPath:    dbPath + ".lock",
		manifestDir: manifestDir,
		entries:     make(map[string]ResumeEntry),
	}
	err := db.withFileLock(false, func() error {
		return db.reloadLocked()
	})
	if err != nil {
		return nil, err
	}
	return db, nil
}

func (db *ResumeDB) withFileLock(exclusive bool, fn func() error) error {
	f, err := os.OpenFile(db.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open resume.db lock: %w", err)
	}
	defer f.Close()

	if err := lockFile(f, exclusive); err != nil {
		return fmt.Errorf("flock resume.db: %w", err)
	}
	defer unlockFile(f)
	return fn()
}

func (db *ResumeDB) reloadLocked() error {
	raw, err := os.ReadFile(db.dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			db.entries = make(map[string]ResumeEntry)
			return nil
		}
		return fmt.Errorf("read resume.db: %w", err)
	}
	if len(raw) == 0 {
		db.entries = make(map[string]ResumeEntry)
		return nil
	}
	var disk resumeDBFile
	if err := json.Unmarshal(raw, &disk); err != nil {
		return fmt.Errorf("decode resume.db: %w", err)
	}
	next := make(map[string]ResumeEntry, len(disk.Transfers))
	maps.Copy(next, disk.Transfers)
	db.entries = next
	return nil
}

// Upsert persists the Manifest file (when m != nil) and updates resume.db atomically under flock.
func (db *ResumeDB) Upsert(entry ResumeEntry, m *Manifest) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if entry.UploadID == "" && m != nil {
		entry.UploadID = m.UploadID
	}
	if entry.UploadID == "" {
		return fmt.Errorf("resume entry requires upload_id")
	}
	if entry.ManifestPath == "" {
		entry.ManifestPath = filepath.Join(db.manifestDir, entry.UploadID+".json")
	}
	now := time.Now().UTC()
	entry.UpdatedAt = now
	if m != nil {
		m.UpdatedAt = now
		if err := SaveAtomic(entry.ManifestPath, m); err != nil {
			return err
		}
	}
	return db.withFileLock(true, func() error {
		if err := db.reloadLocked(); err != nil {
			return err
		}
		db.entries[entry.UploadID] = entry
		return db.flushLocked()
	})
}

// GetByID retrieves a ResumeEntry and its Manifest by UploadID.
func (db *ResumeDB) GetByID(uploadID string) (*ResumeEntry, *Manifest, error) {
	db.mu.Lock()
	_ = db.withFileLock(false, db.reloadLocked)
	entry, ok := db.entries[uploadID]
	db.mu.Unlock()
	if !ok {
		return nil, nil, os.ErrNotExist
	}
	if entry.ManifestPath == "" {
		return &entry, nil, nil
	}
	m, err := LoadManifest(entry.ManifestPath)
	if err != nil {
		return &entry, nil, err
	}
	return &entry, m, nil
}

// Find locates an entry matching remotePath and/or localPathOrID.
func (db *ResumeDB) Find(remotePath, localPathOrID string) (*ResumeEntry, *Manifest, error) {
	db.mu.Lock()
	_ = db.withFileLock(false, db.reloadLocked)
	var matched *ResumeEntry
	for _, e := range db.entries {
		if localPathOrID != "" && e.UploadID == localPathOrID {
			cp := e
			matched = &cp
			break
		}
		if remotePath != "" && e.RemotePath != remotePath {
			continue
		}
		if localPathOrID != "" && e.LocalPath != localPathOrID {
			continue
		}
		if matched == nil || e.UpdatedAt.After(matched.UpdatedAt) {
			cp := e
			matched = &cp
		}
	}
	db.mu.Unlock()

	if matched == nil {
		return nil, nil, os.ErrNotExist
	}
	if matched.ManifestPath == "" {
		return matched, nil, nil
	}
	m, err := LoadManifest(matched.ManifestPath)
	if err != nil {
		return matched, nil, err
	}
	return matched, m, nil
}

// List returns all incomplete ResumeEntry records sorted by UpdatedAt descending.
func (db *ResumeDB) List() []ResumeEntry {
	db.mu.Lock()
	_ = db.withFileLock(false, db.reloadLocked)
	out := make([]ResumeEntry, 0, len(db.entries))
	for _, e := range db.entries {
		out = append(out, e)
	}
	db.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// Delete removes uploadID from resume.db under flock and deletes its manifest JSON file if present.
func (db *ResumeDB) Delete(uploadID string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	var manifestPath string
	err := db.withFileLock(true, func() error {
		if err := db.reloadLocked(); err != nil {
			return err
		}
		if entry, ok := db.entries[uploadID]; ok {
			manifestPath = entry.ManifestPath
		}
		delete(db.entries, uploadID)
		return db.flushLocked()
	})
	if err != nil {
		return err
	}
	if manifestPath != "" {
		_ = os.Remove(manifestPath)
	} else {
		_ = os.Remove(filepath.Join(db.manifestDir, uploadID+".json"))
	}
	return nil
}

func (db *ResumeDB) flushLocked() error {
	disk := resumeDBFile{
		Version:   1,
		Transfers: db.entries,
	}
	return SaveAtomic(db.dbPath, &disk)
}
