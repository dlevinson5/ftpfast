package ftp

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ftpfast/internal/manifest"
)

var (
	// ErrTLSFailed indicates AUTH TLS negotiation or certificate verification failed.
	ErrTLSFailed = errors.New("ftp TLS negotiation failed")
	// ErrNoUpload is returned when SITE MPSTATUS/MPABORT finds no active multipart upload (450).
	ErrNoUpload = errors.New("no active multipart upload for path")
)

// ReplyError is an unexpected FTP reply code.
type ReplyError struct {
	Code int
	Msg  string
}

func (e *ReplyError) Error() string { return fmt.Sprintf("ftp %d: %s", e.Code, e.Msg) }

// IsNotFound reports whether err is a permanent 550 reply (missing file, access denied).
func IsNotFound(err error) bool {
	var re *ReplyError
	return errors.As(err, &re) && re.Code == 550
}

// DialOptions configures an FTP/FTPS client session.
type DialOptions struct {
	Host               string
	Port               int
	Username           string
	Password           string
	UseTLS             bool
	TLSMinVersion      uint16
	InsecureSkipVerify bool
	ClientSessionCache tls.ClientSessionCache
	Timeout            time.Duration
}

// Client is a single authenticated FTP/FTPS control session.
type Client struct {
	opts          DialOptions
	raw           net.Conn
	conn          net.Conn
	r             *bufio.Reader
	tlsCfg        *tls.Config
	feats         map[string]string
	dataProtected bool
	broken        atomic.Bool
}

// Dial connects, negotiates explicit FTPS (when UseTLS), logs in, selects TYPE I, and reads FEAT.
func Dial(ctx context.Context, opts DialOptions) (*Client, error) {
	if opts.Port == 0 {
		opts.Port = 21
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.TLSMinVersion == 0 {
		opts.TLSMinVersion = tls.VersionTLS12
	}
	d := net.Dialer{Timeout: opts.Timeout}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)))
	if err != nil {
		return nil, err
	}
	c := &Client{
		opts:  opts,
		raw:   raw,
		conn:  raw,
		r:     bufio.NewReader(raw),
		feats: map[string]string{},
	}
	stop := c.watch(ctx)
	defer stop()

	fail := func(e error) (*Client, error) {
		_ = raw.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, e
	}

	code, msg, err := c.readReply(opts.Timeout)
	if err != nil {
		return fail(err)
	}
	if code != 220 {
		return fail(&ReplyError{code, msg})
	}

	if opts.UseTLS {
		if opts.ClientSessionCache == nil {
			opts.ClientSessionCache = tls.NewLRUClientSessionCache(64)
			c.opts.ClientSessionCache = opts.ClientSessionCache
		}
		c.tlsCfg = &tls.Config{
			ServerName:         opts.Host,
			MinVersion:         opts.TLSMinVersion,
			InsecureSkipVerify: opts.InsecureSkipVerify, //nolint:gosec // user opt-in
			ClientSessionCache: opts.ClientSessionCache,
		}
		if code, msg, err = c.cmd("AUTH TLS"); err != nil {
			return fail(err)
		} else if code != 234 {
			return fail(fmt.Errorf("%w: AUTH TLS rejected: %d %s", ErrTLSFailed, code, msg))
		}
		tc := tls.Client(raw, c.tlsCfg)
		_ = tc.SetDeadline(time.Now().Add(opts.Timeout))
		if err := tc.HandshakeContext(ctx); err != nil {
			return fail(fmt.Errorf("%w: %v", ErrTLSFailed, err))
		}
		_ = tc.SetDeadline(time.Time{})
		c.conn = tc
		c.r = bufio.NewReader(tc)
		if code, msg, err = c.cmd("PBSZ 0"); err != nil || code != 200 {
			return fail(replyOr(err, code, msg))
		}
		if code, msg, err = c.cmd("PROT P"); err != nil || code != 200 {
			return fail(replyOr(err, code, msg))
		}
		c.dataProtected = true
	}

	code, msg, err = c.cmd("USER %s", opts.Username)
	if err != nil {
		return fail(err)
	}
	if code == 331 {
		code, msg, err = c.cmd("PASS %s", opts.Password)
		if err != nil {
			return fail(err)
		}
	}
	if code != 230 {
		return fail(fmt.Errorf("%w: %d %s", ErrAuthFailed, code, msg))
	}
	if code, msg, err = c.cmd("TYPE I"); err != nil || code != 200 {
		return fail(replyOr(err, code, msg))
	}
	if code, msg, err = c.cmd("FEAT"); err == nil && code == 211 {
		c.feats = parseFeat(msg)
	}
	return c, nil
}

func replyOr(err error, code int, msg string) error {
	if err != nil {
		return err
	}
	return &ReplyError{code, msg}
}

func parseFeat(msg string) map[string]string {
	out := map[string]string{}
	for line := range strings.SplitSeq(msg, "\n") {
		if !strings.HasPrefix(line, " ") {
			continue
		}
		line = strings.TrimSpace(line)
		k, v, _ := strings.Cut(line, " ")
		out[strings.ToUpper(k)] = strings.TrimSpace(v)
	}
	return out
}

// HasXMP reports whether the server advertised the X-MP multipart extension.
func (c *Client) HasXMP() bool { _, ok := c.feats["X-MP"]; return ok }

// HasRestStream reports whether the server advertised REST STREAM (required for range downloads).
func (c *Client) HasRestStream() bool {
	return strings.Contains(strings.ToUpper(c.feats["REST"]), "STREAM")
}

// watch closes the control (and extra data) connections if ctx is cancelled mid-operation.
func (c *Client) watch(ctx context.Context, extra ...net.Conn) func() {
	if ctx == nil || ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	raw := c.raw
	go func() {
		select {
		case <-ctx.Done():
			c.broken.Store(true)
			_ = raw.Close()
			for _, e := range extra {
				if e != nil {
					_ = e.Close()
				}
			}
		case <-done:
		}
	}()
	return func() { close(done) }
}

func (c *Client) readReply(timeout time.Duration) (int, string, error) {
	if timeout > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	} else {
		_ = c.conn.SetReadDeadline(time.Time{})
	}
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	var lines []string
	expect := ""
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			c.broken.Store(true)
			return 0, strings.Join(lines, "\n"), err
		}
		line = strings.TrimRight(line, "\r\n")
		lines = append(lines, line)
		if len(line) < 3 {
			continue
		}
		if expect == "" {
			if len(line) >= 4 && line[3] == '-' {
				expect = line[:3] + " "
				continue
			}
			code, err := strconv.Atoi(line[:3])
			if err != nil {
				return 0, line, fmt.Errorf("malformed FTP reply %q", line)
			}
			return code, strings.Join(lines, "\n"), nil
		}
		if strings.HasPrefix(line, expect) {
			code, _ := strconv.Atoi(line[:3])
			return code, strings.Join(lines, "\n"), nil
		}
	}
}

func (c *Client) send(format string, args ...any) error {
	line := fmt.Sprintf(format, args...)
	if strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("invalid FTP command: contains CR/LF")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.opts.Timeout))
	_, err := io.WriteString(c.conn, line+"\r\n")
	_ = c.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		c.broken.Store(true)
	}
	return err
}

func (c *Client) cmdT(timeout time.Duration, format string, args ...any) (int, string, error) {
	if err := c.send(format, args...); err != nil {
		return 0, "", err
	}
	return c.readReply(timeout)
}

func (c *Client) cmd(format string, args ...any) (int, string, error) {
	return c.cmdT(c.opts.Timeout, format, args...)
}

func (c *Client) expect(want int, format string, args ...any) (string, error) {
	code, msg, err := c.cmd(format, args...)
	if err != nil {
		return msg, err
	}
	if code != want {
		return msg, &ReplyError{code, msg}
	}
	return msg, nil
}

func (c *Client) openData(ctx context.Context) (net.Conn, error) {
	var port int
	code, msg, err := c.cmd("EPSV")
	if err != nil {
		return nil, err
	}
	if code == 229 {
		s, e := strings.Index(msg, "(|||"), strings.LastIndex(msg, "|)")
		if s < 0 || e <= s+4 {
			return nil, fmt.Errorf("malformed EPSV reply %q", msg)
		}
		if port, err = strconv.Atoi(msg[s+4 : e]); err != nil {
			return nil, fmt.Errorf("malformed EPSV port in %q", msg)
		}
	} else {
		code, msg, err = c.cmd("PASV")
		if err != nil {
			return nil, err
		}
		if code != 227 {
			return nil, &ReplyError{code, msg}
		}
		s, e := strings.Index(msg, "("), strings.Index(msg, ")")
		if s < 0 || e < s {
			return nil, fmt.Errorf("malformed PASV reply %q", msg)
		}
		nums := strings.Split(msg[s+1:e], ",")
		if len(nums) != 6 {
			return nil, fmt.Errorf("malformed PASV reply %q", msg)
		}
		p1, _ := strconv.Atoi(strings.TrimSpace(nums[4]))
		p2, _ := strconv.Atoi(strings.TrimSpace(nums[5]))
		port = p1*256 + p2
	}
	// Always dial the control host (NAT-safe), ignoring any advertised PASV address.
	d := net.Dialer{Timeout: c.opts.Timeout}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(c.opts.Host, strconv.Itoa(port)))
}

// startTransfer opens a data connection, issues optional REST and the transfer command, and
// returns the (TLS-wrapped when PROT P) data connection after the 150/125 preliminary reply.
func (c *Client) startTransfer(ctx context.Context, rest int64, format string, args ...any) (net.Conn, func(), error) {
	raw, err := c.openData(ctx)
	if err != nil {
		return nil, nil, err
	}
	stop := c.watch(ctx, raw)
	cleanup := func() { stop(); _ = raw.Close() }
	if rest > 0 {
		if _, err := c.expect(350, "REST %d", rest); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	code, msg, err := c.cmd(format, args...)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if code != 150 && code != 125 {
		cleanup()
		return nil, nil, &ReplyError{code, msg}
	}
	var dc net.Conn = raw
	if c.dataProtected {
		tc := tls.Client(raw, c.tlsCfg)
		_ = tc.SetDeadline(time.Now().Add(c.opts.Timeout))
		if err := tc.HandshakeContext(ctx); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("%w: data channel: %v", ErrTLSFailed, err)
		}
		_ = tc.SetDeadline(time.Time{})
		dc = tc
	}
	return dc, stop, nil
}

func (c *Client) finishTransfer(ctx context.Context, okCodes ...int) error {
	code, msg, err := c.readReply(0)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if slices.Contains(okCodes, code) {
		return nil
	}
	return &ReplyError{code, msg}
}

func (c *Client) storLine(ctx context.Context, rest int64, r io.Reader, format string, args ...any) error {
	dc, stop, err := c.startTransfer(ctx, rest, format, args...)
	if err != nil {
		return err
	}
	defer stop()
	_, copyErr := io.Copy(dc, r)
	closeErr := dc.Close()
	finErr := c.finishTransfer(ctx, 226, 250)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if finErr != nil {
		return finErr
	}
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// Stor uploads r to remotePath with a single data stream (optionally resuming at restOffset).
func (c *Client) Stor(ctx context.Context, remotePath string, restOffset int64, r io.Reader) error {
	return c.storLine(ctx, restOffset, r, "STOR %s", remotePath)
}

// RetrRange downloads [offset, offset+length) of remotePath into w; length < 0 reads to EOF.
func (c *Client) RetrRange(ctx context.Context, remotePath string, offset, length int64, w io.Writer) (int64, error) {
	dc, stop, err := c.startTransfer(ctx, offset, "RETR %s", remotePath)
	if err != nil {
		return 0, err
	}
	defer stop()
	var n int64
	var copyErr error
	if length >= 0 {
		n, copyErr = io.Copy(w, io.LimitReader(dc, length))
	} else {
		n, copyErr = io.Copy(w, dc)
	}
	_ = dc.Close()
	var finErr error
	if length >= 0 {
		// Closing an interior range early makes the server answer 426/451; that is expected.
		finErr = c.finishTransfer(ctx, 226, 250, 426, 451)
	} else {
		finErr = c.finishTransfer(ctx, 226, 250)
	}
	if ctx.Err() != nil {
		return n, ctx.Err()
	}
	if copyErr != nil {
		return n, copyErr
	}
	if finErr != nil {
		return n, finErr
	}
	if length >= 0 && n != length {
		return n, fmt.Errorf("short range read: got %d of %d bytes", n, length)
	}
	return n, nil
}

func (c *Client) readListing(ctx context.Context, verb, p string) ([]string, error) {
	var dc net.Conn
	var stop func()
	var err error
	if p == "" {
		dc, stop, err = c.startTransfer(ctx, 0, "%s", verb)
	} else {
		dc, stop, err = c.startTransfer(ctx, 0, "%s %s", verb, p)
	}
	if err != nil {
		return nil, err
	}
	defer stop()
	data, rErr := io.ReadAll(dc)
	_ = dc.Close()
	if err := c.finishTransfer(ctx, 226, 250); err != nil {
		return nil, err
	}
	if rErr != nil {
		return nil, rErr
	}
	var lines []string
	for l := range strings.SplitSeq(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

// List returns raw LIST lines for p.
func (c *Client) List(ctx context.Context, p string) ([]string, error) {
	return c.readListing(ctx, "LIST", p)
}

// Nlst returns bare names for p.
func (c *Client) Nlst(ctx context.Context, p string) ([]string, error) {
	return c.readListing(ctx, "NLST", p)
}

// Pwd returns the current working directory.
func (c *Client) Pwd() (string, error) {
	msg, err := c.expect(257, "PWD")
	if err != nil {
		return "", err
	}
	if s, e := strings.Index(msg, `"`), strings.LastIndex(msg, `"`); s >= 0 && e > s {
		return msg[s+1 : e], nil
	}
	return "", fmt.Errorf("malformed PWD reply %q", msg)
}

// Cwd changes the working directory.
func (c *Client) Cwd(p string) error { _, err := c.expect(250, "CWD %s", p); return err }

// Mkdir creates a single directory.
func (c *Client) Mkdir(p string) error { _, err := c.expect(257, "MKD %s", p); return err }

// MkdirAll creates p and any missing parents (existing directories are tolerated).
func (c *Client) MkdirAll(p string) error {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	cur := ""
	if strings.HasPrefix(p, "/") {
		cur = "/"
	}
	var lastErr error
	for _, s := range segs {
		if s == "" {
			continue
		}
		if cur == "" || cur == "/" {
			cur += s
		} else {
			cur += "/" + s
		}
		lastErr = c.Mkdir(cur)
	}
	if lastErr != nil {
		// Final segment may already exist; confirm via CWD round-trip.
		pwd, perr := c.Pwd()
		if perr == nil && c.Cwd(cur) == nil {
			_ = c.Cwd(pwd)
			return nil
		}
	}
	return lastErr
}

// Remove deletes a file.
func (c *Client) Remove(p string) error { _, err := c.expect(250, "DELE %s", p); return err }

// RemoveDir deletes an empty directory.
func (c *Client) RemoveDir(p string) error { _, err := c.expect(250, "RMD %s", p); return err }

// Rename moves a remote file or directory (RNFR/RNTO).
func (c *Client) Rename(from, to string) error {
	if _, err := c.expect(350, "RNFR %s", from); err != nil {
		return err
	}
	_, err := c.expect(250, "RNTO %s", to)
	return err
}

// Cdup changes to the parent directory.
func (c *Client) Cdup() error { _, err := c.expect(250, "CDUP"); return err }

// Noop is a keepalive that also verifies the control connection.
func (c *Client) Noop() error { _, err := c.expect(200, "NOOP"); return err }

// Size returns the remote file size in bytes.
func (c *Client) Size(p string) (int64, error) {
	msg, err := c.expect(213, "SIZE %s", p)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(msg)
	return strconv.ParseInt(fields[len(fields)-1], 10, 64)
}

// Mdtm returns the remote modification time.
func (c *Client) Mdtm(p string) (time.Time, error) {
	msg, err := c.expect(213, "MDTM %s", p)
	if err != nil {
		return time.Time{}, err
	}
	fields := strings.Fields(msg)
	return time.Parse("20060102150405", fields[len(fields)-1])
}

// SiteMPInit starts (or idempotently resumes) a server-side multipart upload.
func (c *Client) SiteMPInit(partSize, totalSize int64, remotePath string) (string, int64, error) {
	msg, err := c.expect(200, "SITE MPINIT %d %d %s", partSize, totalSize, remotePath)
	if err != nil {
		return "", 0, err
	}
	var id string
	actual := partSize
	for tok := range strings.FieldsSeq(msg) {
		switch {
		case strings.HasPrefix(tok, "upload_id="):
			id = strings.TrimPrefix(tok, "upload_id=")
		case strings.HasPrefix(tok, "part_size="):
			if v, err := strconv.ParseInt(strings.TrimPrefix(tok, "part_size="), 10, 64); err == nil {
				actual = v
			}
		}
	}
	if id == "" {
		return "", 0, fmt.Errorf("MPINIT reply missing upload_id: %q", msg)
	}
	return id, actual, nil
}

// SiteMPPartStor arms part partNum with SITE MPPART and streams its bytes via STOR.
func (c *Client) SiteMPPartStor(ctx context.Context, uploadID string, partNum int, size int64, sha256Hex, remotePath string, r io.Reader) error {
	if _, err := c.expect(200, "SITE MPPART %s %d %d %s", uploadID, partNum, size, sha256Hex); err != nil {
		return err
	}
	return c.storLine(ctx, 0, r, "STOR %s", remotePath)
}

// SiteMPComplete commits the multipart upload (may take a while for very large files).
func (c *Client) SiteMPComplete(uploadID string) error {
	code, msg, err := c.cmdT(0, "SITE MPCOMPLETE %s", uploadID)
	if err != nil {
		return err
	}
	if code != 200 {
		return &ReplyError{code, msg}
	}
	return nil
}

// SiteMPStatus returns the server's view of the active upload for remotePath.
func (c *Client) SiteMPStatus(remotePath string) (*manifest.StatusReport, error) {
	code, msg, err := c.cmd("SITE MPSTATUS %s", remotePath)
	if err != nil {
		return nil, err
	}
	if code == 450 {
		return nil, ErrNoUpload
	}
	if code != 200 {
		return nil, &ReplyError{code, msg}
	}
	idx := strings.Index(msg, "{")
	if idx < 0 {
		return nil, fmt.Errorf("MPSTATUS reply missing JSON: %q", msg)
	}
	var rep manifest.StatusReport
	if err := json.Unmarshal([]byte(msg[idx:]), &rep); err != nil {
		return nil, fmt.Errorf("decode MPSTATUS: %w", err)
	}
	return &rep, nil
}

// SiteMPAbort aborts the active upload for remotePath (or "upload_id=<id>").
func (c *Client) SiteMPAbort(remotePath string) (string, error) {
	code, msg, err := c.cmd("SITE MPABORT %s", remotePath)
	if err != nil {
		return "", err
	}
	if code == 450 {
		return "", ErrNoUpload
	}
	if code != 200 {
		return "", &ReplyError{code, msg}
	}
	for tok := range strings.FieldsSeq(msg) {
		if after, ok := strings.CutPrefix(tok, "upload_id="); ok {
			return after, nil
		}
	}
	return "", nil
}

// Close sends QUIT (best effort) and closes the control connection.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if !c.broken.Load() {
		_, _, _ = c.cmdT(2*time.Second, "QUIT")
	}
	return c.raw.Close()
}
