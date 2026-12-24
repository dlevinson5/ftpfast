package ftpfast

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Transfer modes reported in [TransferResult].Mode.
const (
	// ModeMultipart is a parallel upload using the X-MP verbs.
	ModeMultipart = "multipart"
	// ModeRange is a parallel download using REST + RETR ranges.
	ModeRange = "range"
	// ModeStream is a plain single-stream STOR or RETR.
	ModeStream = "stream"
)

// FileEntry is one parsed line of a LIST response.
type FileEntry struct {
	// Name is the file or directory name (may contain spaces).
	Name string
	// Size is the size in bytes (0 for directories if unreported).
	Size int64
	// IsDirectory is true for directories.
	IsDirectory bool
	// IsSymlink is true for symbolic links.
	IsSymlink bool
	// ModifiedTime is the modification time in UTC; the zero time if it could not be parsed.
	ModifiedTime time.Time
	// Permissions is the 10 character mode string, for example "-rw-r--r--".
	Permissions string
	// Raw is the unparsed LIST line.
	Raw string
}

// TransferResult summarises one completed transfer.
type TransferResult struct {
	// Direction is "upload" or "download".
	Direction string
	// LocalPath is the local path (empty for in-memory transfers).
	LocalPath string
	// RemotePath is the remote path.
	RemotePath string
	// UploadID is the server's multipart upload id (empty unless Mode is "multipart").
	UploadID string
	// BytesTransferred is the number of bytes moved.
	BytesTransferred int64
	// Parts is the number of parts or ranges (1 for single streams).
	Parts int
	// Mode is "multipart", "range" or "stream".
	Mode string
	// DurationMs is the wall-clock duration in milliseconds.
	DurationMs int64
	// ThroughputMBps is the average throughput in decimal megabytes per second.
	ThroughputMBps float64
}

func newResult(direction, local, remote, uploadID, mode string, bytes int64, parts int, start time.Time) *TransferResult {
	d := time.Since(start)
	r := &TransferResult{
		Direction:        direction,
		LocalPath:        local,
		RemotePath:       remote,
		UploadID:         uploadID,
		BytesTransferred: bytes,
		Parts:            parts,
		Mode:             mode,
		DurationMs:       d.Milliseconds(),
	}
	if d > 0 {
		r.ThroughputMBps = float64(bytes) / 1e6 / d.Seconds()
	}
	return r
}

// PartInfo describes one part of a server-side multipart upload.
type PartInfo struct {
	PartNumber int    `json:"part_number"`
	Offset     int64  `json:"offset"`
	Size       int64  `json:"size"`
	Digest     string `json:"digest"`
	Uploaded   bool   `json:"uploaded"`
}

// MultipartStatus is the server's view of an in-flight multipart upload (SITE MPSTATUS).
type MultipartStatus struct {
	UploadID         string     `json:"upload_id"`
	RemotePath       string     `json:"remote_path"`
	TotalSize        int64      `json:"total_size"`
	PartSize         int64      `json:"part_size"`
	CompletedParts   []int      `json:"completed_parts"`
	ContiguousOffset int64      `json:"contiguous_offset"`
	Parts            []PartInfo `json:"parts"`
}

var listRe = regexp.MustCompile(`^([\-dlcbps])([rwxsStT\-]{9})[+@.]?\s+\d+\s+\S+\s+\S+\s+(\d+)\s+(\w{3})\s+(\d{1,2})\s+(\d{2}:\d{2}|\d{4})\s(.+)$`)

// parseListLine parses a Unix style LIST line. Lines that cannot be parsed
// are returned with Name set to the raw line.
func parseListLine(line string, now time.Time) FileEntry {
	e := FileEntry{Name: line, Raw: line}
	m := listRe.FindStringSubmatch(line)
	if m == nil {
		return e
	}
	e.Permissions = m[1] + m[2]
	e.IsDirectory = m[1] == "d"
	e.IsSymlink = m[1] == "l"
	e.Size, _ = strconv.ParseInt(m[3], 10, 64)
	e.Name = m[7]
	if e.IsSymlink {
		if i := strings.Index(e.Name, " -> "); i >= 0 {
			e.Name = e.Name[:i]
		}
	}
	e.ModifiedTime = parseListTime(m[4], m[5], m[6], now)
	return e
}

func parseListTime(mon, day, timeOrYear string, now time.Time) time.Time {
	if strings.Contains(timeOrYear, ":") {
		t, err := time.Parse("Jan 2 15:04 2006", mon+" "+day+" "+timeOrYear+" "+strconv.Itoa(now.UTC().Year()))
		if err != nil {
			return time.Time{}
		}
		if t.After(now.UTC().Add(24 * time.Hour)) {
			t = t.AddDate(-1, 0, 0)
		}
		return t
	}
	t, err := time.Parse("Jan 2 2006", mon+" "+day+" "+timeOrYear)
	if err != nil {
		return time.Time{}
	}
	return t
}
