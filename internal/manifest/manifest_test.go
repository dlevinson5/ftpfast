package manifest_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ftpfast/internal/manifest"
)

func TestManifestSchemaAndContiguousOffset(t *testing.T) {
	partSize := int64(16 << 20)
	parts := manifest.PlanParts(4*partSize, partSize)
	if len(parts) != 4 {
		t.Fatalf("len(parts) = %d, want 4", len(parts))
	}
	parts[0].Uploaded = true
	parts[0].Digest = "sha256:aaa"
	parts[1].Uploaded = true
	parts[1].Digest = "sha256:bbb"
	parts[3].Uploaded = true
	parts[3].Digest = "sha256:ddd"

	m := &manifest.Manifest{
		UploadID:   "mp-9f8e7d6c",
		RemotePath: "/ingest/media-ingest/master.mov",
		LocalPath:  "/Volumes/RAID/master.mov",
		TotalSize:  4 * partSize,
		PartSize:   partSize,
		Parts:      parts,
		UpdatedAt:  time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC),
	}

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"upload_id", "remote_path", "local_path", "total_size", "part_size", "parts", "updated_at"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("missing top-level JSON key %q in %s", key, string(raw))
		}
	}
	partArr := decoded["parts"].([]any)
	part0 := partArr[0].(map[string]any)
	for _, pKey := range []string{"part_number", "offset", "size", "digest", "uploaded"} {
		if _, ok := part0[pKey]; !ok {
			t.Fatalf("missing part JSON key %q in %s", pKey, string(raw))
		}
	}

	wantCompleted := []int{1, 2, 4}
	if got := m.CompletedPartNumbers(); !reflect.DeepEqual(got, wantCompleted) {
		t.Fatalf("CompletedPartNumbers() = %v, want %v", got, wantCompleted)
	}
	if got := m.ContiguousOffset(); got != 2*partSize {
		t.Fatalf("ContiguousOffset() = %d, want %d", got, 2*partSize)
	}

	hexSum, n, err := manifest.ComputeSHA256Hex(strings.NewReader("hello world"))
	if err != nil || n != 11 {
		t.Fatalf("ComputeSHA256Hex err=%v n=%d", err, n)
	}
	if hexSum != "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9" {
		t.Fatalf("unexpected sha256: %s", hexSum)
	}
}

func TestPlanPartsEdgeCases(t *testing.T) {
	if got := manifest.PlanParts(0, manifest.DefaultPartSize); len(got) != 0 {
		t.Fatalf("PlanParts(0) len = %d, want 0", len(got))
	}

	ps := int64(16 << 20)
	got := manifest.PlanParts(ps+5, ps)
	if len(got) != 2 {
		t.Fatalf("PlanParts(16MiB+5) len = %d, want 2", len(got))
	}
	if got[0].PartNumber != 1 || got[0].Offset != 0 || got[0].Size != ps {
		t.Fatalf("part[0] = %+v", got[0])
	}
	if got[1].PartNumber != 2 || got[1].Offset != ps || got[1].Size != 5 {
		t.Fatalf("part[1] = %+v", got[1])
	}

	if c := manifest.ClampPartSize(0); c != manifest.DefaultPartSize {
		t.Fatalf("ClampPartSize(0) = %d, want %d", c, manifest.DefaultPartSize)
	}
	if c := manifest.ClampPartSize(1 << 20); c != manifest.MinPartSize {
		t.Fatalf("ClampPartSize(1MiB) = %d, want %d", c, manifest.MinPartSize)
	}
	if c := manifest.ClampPartSize(10 << 30); c != manifest.MaxPartSize {
		t.Fatalf("ClampPartSize(10GiB) = %d, want %d", c, manifest.MaxPartSize)
	}
}

func TestResumeDBPersistence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "resume.db")
	manifestDir := filepath.Join(dir, "manifests")

	db, err := manifest.OpenResumeDB(dbPath, manifestDir)
	if err != nil {
		t.Fatalf("OpenResumeDB failed: %v", err)
	}

	m := &manifest.Manifest{
		UploadID:   "mp-aabbccdd",
		RemotePath: "/ingest/clip.mov",
		LocalPath:  filepath.Join(dir, "clip.mov"),
		TotalSize:  10485760,
		PartSize:   5242880,
		Parts:      manifest.PlanParts(10485760, 5242880),
		UpdatedAt:  time.Now().UTC(),
	}
	entry := manifest.ResumeEntry{
		UploadID:   m.UploadID,
		Direction:  "upload",
		Profile:    "default",
		RemotePath: m.RemotePath,
		LocalPath:  m.LocalPath,
		TotalSize:  m.TotalSize,
		PartSize:   m.PartSize,
		UpdatedAt:  m.UpdatedAt,
	}
	if err := db.Upsert(entry, m); err != nil {
		t.Fatalf("Upsert failed: %v", err)
	}

	// Re-open from disk to prove atomic persistence
	db2, err := manifest.OpenResumeDB(dbPath, manifestDir)
	if err != nil {
		t.Fatalf("re-open ResumeDB failed: %v", err)
	}
	list := db2.List()
	if len(list) != 1 || list[0].UploadID != "mp-aabbccdd" {
		t.Fatalf("List() = %+v, want 1 entry mp-aabbccdd", list)
	}

	foundEntry, foundManifest, err := db2.Find("/ingest/clip.mov", m.LocalPath)
	if err != nil || foundEntry == nil || foundManifest == nil {
		t.Fatalf("Find failed: entry=%v manifest=%v err=%v", foundEntry, foundManifest, err)
	}
	if foundManifest.UploadID != "mp-aabbccdd" || len(foundManifest.Parts) != 2 {
		t.Fatalf("unexpected manifest: %+v", foundManifest)
	}

	manifestFile := filepath.Join(manifestDir, "mp-aabbccdd.json")
	if _, err := os.Stat(manifestFile); err != nil {
		t.Fatalf("expected manifest file at %s: %v", manifestFile, err)
	}

	if err := db2.Delete("mp-aabbccdd"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := os.Stat(manifestFile); !os.IsNotExist(err) {
		t.Fatalf("expected manifest file deleted, stat err = %v", err)
	}
	if len(db2.List()) != 0 {
		t.Fatalf("expected empty ResumeDB after Delete, got %+v", db2.List())
	}
}

func TestResumeDBConcurrentInstancesMerge(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "resume.db")
	manifestDir := filepath.Join(dir, "manifests")

	// Two separate ResumeDB instances opened BEFORE either writes (simulating two CLI processes)
	dbA, err := manifest.OpenResumeDB(dbPath, manifestDir)
	if err != nil {
		t.Fatal(err)
	}
	dbB, err := manifest.OpenResumeDB(dbPath, manifestDir)
	if err != nil {
		t.Fatal(err)
	}

	mA := &manifest.Manifest{UploadID: "mp-proc-a", RemotePath: "/a.bin", LocalPath: "/tmp/a.bin", TotalSize: 100, PartSize: manifest.MinPartSize}
	mB := &manifest.Manifest{UploadID: "mp-proc-b", RemotePath: "/b.bin", LocalPath: "/tmp/b.bin", TotalSize: 200, PartSize: manifest.MinPartSize}

	if err := dbA.Upsert(manifest.ResumeEntry{UploadID: "mp-proc-a", Direction: "upload", RemotePath: "/a.bin", LocalPath: "/tmp/a.bin"}, mA); err != nil {
		t.Fatal(err)
	}
	if err := dbB.Upsert(manifest.ResumeEntry{UploadID: "mp-proc-b", Direction: "upload", RemotePath: "/b.bin", LocalPath: "/tmp/b.bin"}, mB); err != nil {
		t.Fatal(err)
	}

	dbCheck, err := manifest.OpenResumeDB(dbPath, manifestDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(dbCheck.List()); got != 2 {
		t.Fatalf("expected 2 merged entries across independent ResumeDB handles, got %d: %+v", got, dbCheck.List())
	}
}
