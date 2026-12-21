package manifest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	MinPartSize     int64 = 5 << 20  // 5 MiB
	MaxPartSize     int64 = 5 << 30  // 5 GiB
	DefaultPartSize int64 = 16 << 20 // 16 MiB
)

// ClampPartSize enforces SPEC.md §3 part size bounds [5 MiB, 5 GiB] with 16 MiB default.
func ClampPartSize(size int64) int64 {
	if size <= 0 {
		return DefaultPartSize
	}
	if size < MinPartSize {
		return MinPartSize
	}
	if size > MaxPartSize {
		return MaxPartSize
	}
	return size
}

// PartRecord matches the SPEC.md §4 part schema.
type PartRecord struct {
	PartNumber int    `json:"part_number"`
	Offset     int64  `json:"offset"`
	Size       int64  `json:"size"`
	Digest     string `json:"digest"`
	Uploaded   bool   `json:"uploaded"`
}

// StatusReport summarizes an active server-side multipart upload for SITE MPSTATUS.
type StatusReport struct {
	UploadID         string       `json:"upload_id"`
	RemotePath       string       `json:"remote_path"`
	TotalSize        int64        `json:"total_size"`
	PartSize         int64        `json:"part_size"`
	CompletedParts   []int        `json:"completed_parts"`
	ContiguousOffset int64        `json:"contiguous_offset"`
	Parts            []PartRecord `json:"parts"`
}

// Manifest matches the SPEC.md §4 resume manifest record schema.
type Manifest struct {
	UploadID   string       `json:"upload_id"`
	RemotePath string       `json:"remote_path"`
	LocalPath  string       `json:"local_path"`
	TotalSize  int64        `json:"total_size"`
	PartSize   int64        `json:"part_size"`
	Parts      []PartRecord `json:"parts"`
	UpdatedAt  time.Time    `json:"updated_at"`

	// Server-only or download-resume metadata (omitted when empty)
	User          string `json:"user,omitempty"`
	DestFSPath    string `json:"dest_fs_path,omitempty"`
	StreamMode    bool   `json:"stream_mode,omitempty"`
	RemoteModTime string `json:"remote_mod_time,omitempty"`
}

// NewUploadID generates a random "mp-<16-hex>" identifier.
func NewUploadID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate upload_id: %w", err)
	}
	return "mp-" + hex.EncodeToString(b[:]), nil
}

// PlanParts partitions [0, totalSize) into fixed slabs of partSize bytes (1-indexed).
func PlanParts(totalSize, partSize int64) []PartRecord {
	partSize = ClampPartSize(partSize)
	if totalSize <= 0 {
		return []PartRecord{}
	}
	count := (totalSize + partSize - 1) / partSize
	parts := make([]PartRecord, 0, count)
	var offset int64
	for i := int64(1); i <= count; i++ {
		sz := partSize
		if offset+sz > totalSize {
			sz = totalSize - offset
		}
		parts = append(parts, PartRecord{
			PartNumber: int(i),
			Offset:     offset,
			Size:       sz,
		})
		offset += sz
	}
	return parts
}

// CompletedPartNumbers returns sorted 1-indexed part numbers where Uploaded == true.
func (m *Manifest) CompletedPartNumbers() []int {
	if m == nil {
		return nil
	}
	nums := make([]int, 0, len(m.Parts))
	for _, p := range m.Parts {
		if p.Uploaded {
			nums = append(nums, p.PartNumber)
		}
	}
	sort.Ints(nums)
	return nums
}

// ContiguousOffset returns the highest contiguous byte offset from 0 covered by uploaded parts.
func (m *Manifest) ContiguousOffset() int64 {
	if m == nil || len(m.Parts) == 0 {
		return 0
	}
	sorted := make([]PartRecord, len(m.Parts))
	copy(sorted, m.Parts)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].PartNumber < sorted[j].PartNumber
	})
	var contiguous int64
	wantPart := 1
	for _, p := range sorted {
		if !p.Uploaded || p.PartNumber != wantPart || p.Offset != contiguous {
			break
		}
		contiguous += p.Size
		wantPart++
	}
	return contiguous
}

// FormatDigest prefixes a hex SHA-256 string with "sha256:".
func FormatDigest(hexDigest string) string {
	hexDigest = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(hexDigest)), "sha256:")
	return "sha256:" + hexDigest
}

// StripDigestPrefix removes an optional "sha256:" prefix.
func StripDigestPrefix(digest string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(digest)), "sha256:")
}

// ComputeSHA256Hex streams r through crypto/sha256 and returns lowercase hex digest and byte length.
func ComputeSHA256Hex(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// SaveAtomic serializes v as indented JSON to a temp file in filepath.Dir(path), fsyncs, and renames onto path.
func SaveAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".tmp-manifest-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, path, err)
	}
	cleanup = false
	return nil
}

// LoadManifest reads and unmarshals a JSON Manifest from disk.
func LoadManifest(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode manifest %s: %w", path, err)
	}
	return &m, nil
}
