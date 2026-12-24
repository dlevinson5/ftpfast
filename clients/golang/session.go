package ftpfast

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
)

// session is one authenticated FTP/FTPS control connection. The controller
// uses one for standard commands and each transfer worker owns its own.
type session struct {
	cfg           *FTPFastConfig
	raw           net.Conn
	conn          net.Conn
	r             *bufio.Reader
	tlsCfg        *tls.Config
	feats         map[string]string
	dataProtected bool
	broken        atomic.Bool
}

func (c *FTPFastConfig) timeout() time.Duration { return time.Duration(c.TimeoutMs) * time.Millisecond }

// abortErr converts a context error into an ErrAborted-matching error.
func abortErr(ctx context.Context) error {
	return fmt.Errorf("%w: %w", ErrAborted, ctx.Err())
}

// dialSession connects, negotiates explicit FTPS (when enabled), logs in,
// selects TYPE I and reads FEAT.
func dialSession(ctx context.Context, cfg *FTPFastConfig, cache tls.ClientSessionCache) (*session, error) {
	d := net.Dialer{Timeout: cfg.timeout()}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, abortErr(ctx)
		}
		return nil, fmt.Errorf("%w: connect: %v", ErrFTPFast, err)
	}
	c := &session{cfg: cfg, raw: raw, conn: raw, r: bufio.NewReader(raw), feats: map[string]string{}}
	stop := c.watch(ctx)
	defer stop()

	fail := func(e error) (*session, error) {
		_ = raw.Close()
		if ctx.Err() != nil {
			return nil, abortErr(ctx)
		}
		return nil, e
	}

	code, msg, err := c.readReply(cfg.timeout())
	if err != nil {
		return fail(err)
	}
	if code != 220 {
		return fail(newReplyError(code, msg))
	}

	if cfg.TLS {
		c.tlsCfg = &tls.Config{
			ServerName:         cfg.Host,
			MinVersion:         cfg.tlsMin,
			InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec // explicit user opt-in
			ClientSessionCache: cache,
		}
		if code, msg, err = c.cmd("AUTH TLS"); err != nil {
			return fail(err)
		} else if code != 234 {
			return fail(fmt.Errorf("%w: AUTH TLS rejected: %d %s", ErrTLS, code, msg))
		}
		tc := tls.Client(raw, c.tlsCfg)
		_ = tc.SetDeadline(time.Now().Add(cfg.timeout()))
		if err := tc.HandshakeContext(ctx); err != nil {
			return fail(wrapErr(ErrTLS, err))
		}
		_ = tc.SetDeadline(time.Time{})
		c.conn = tc
		c.r = bufio.NewReader(tc)
		if _, err = c.expect(200, "PBSZ 0"); err != nil {
			return fail(err)
		}
		if _, err = c.expect(200, "PROT P"); err != nil {
			return fail(err)
		}
		c.dataProtected = true
	}

	code, msg, err = c.cmd("USER %s", cfg.Username)
	if err != nil {
		return fail(err)
	}
	if code == 331 {
		code, msg, err = c.cmd("PASS %s", cfg.Password)
		if err != nil {
			return fail(err)
		}
	}
	if code != 230 {
		return fail(fmt.Errorf("%w: %d %s", ErrAuthentication, code, msg))
	}
	if _, err = c.expect(200, "TYPE I"); err != nil {
		return fail(err)
	}
	if code, msg, err = c.cmd("FEAT"); err == nil && code == 211 {
		c.feats = parseFeat(msg)
	}
	return c, nil
}

func parseFeat(msg string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(msg, "\n") {
		if !strings.HasPrefix(line, " ") {
			continue
		}
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		out[strings.ToUpper(k)] = strings.TrimSpace(v)
	}
	return out
}

func (c *session) hasXMP() bool { _, ok := c.feats["X-MP"]; return ok }

func (c *session) hasRestStream() bool {
	return strings.Contains(strings.ToUpper(c.feats["REST"]), "STREAM")
}

// watch closes the control (and extra) connections if ctx is cancelled mid-operation.
func (c *session) watch(ctx context.Context, extra ...net.Conn) func() {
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

func (c *session) readReply(timeout time.Duration) (int, string, error) {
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
			return 0, strings.Join(lines, "\n"), fmt.Errorf("%w: reading reply: %v", ErrFTPFast, err)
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
				return 0, line, fmt.Errorf("%w: malformed reply %q", ErrFTPFast, line)
			}
			return code, strings.Join(lines, "\n"), nil
		}
		if strings.HasPrefix(line, expect) {
			code, _ := strconv.Atoi(line[:3])
			return code, strings.Join(lines, "\n"), nil
		}
	}
}

func (c *session) send(format string, args ...any) error {
	line := fmt.Sprintf(format, args...)
	if strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("%w: invalid FTP command: contains CR/LF", ErrFTPFast)
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(c.cfg.timeout()))
	_, err := io.WriteString(c.conn, line+"\r\n")
	_ = c.conn.SetWriteDeadline(time.Time{})
	if err != nil {
		c.broken.Store(true)
		return fmt.Errorf("%w: sending command: %v", ErrFTPFast, err)
	}
	return nil
}

func (c *session) cmdT(timeout time.Duration, format string, args ...any) (int, string, error) {
	if err := c.send(format, args...); err != nil {
		return 0, "", err
	}
	return c.readReply(timeout)
}

func (c *session) cmd(format string, args ...any) (int, string, error) {
	return c.cmdT(c.cfg.timeout(), format, args...)
}

func (c *session) expect(want int, format string, args ...any) (string, error) {
	code, msg, err := c.cmd(format, args...)
	if err != nil {
		return msg, err
	}
	if code != want {
		return msg, newReplyError(code, msg)
	}
	return msg, nil
}

func (c *session) openData(ctx context.Context) (net.Conn, error) {
	var port int
	code, msg, err := c.cmd("EPSV")
	if err != nil {
		return nil, err
	}
	if code == 229 {
		s, e := strings.Index(msg, "(|||"), strings.LastIndex(msg, "|)")
		if s < 0 || e <= s+4 {
			return nil, fmt.Errorf("%w: malformed EPSV reply %q", ErrFTPFast, msg)
		}
		if port, err = strconv.Atoi(msg[s+4 : e]); err != nil {
			return nil, fmt.Errorf("%w: malformed EPSV port in %q", ErrFTPFast, msg)
		}
	} else {
		code, msg, err = c.cmd("PASV")
		if err != nil {
			return nil, err
		}
		if code != 227 {
			return nil, newReplyError(code, msg)
		}
		s, e := strings.Index(msg, "("), strings.Index(msg, ")")
		if s < 0 || e < s {
			return nil, fmt.Errorf("%w: malformed PASV reply %q", ErrFTPFast, msg)
		}
		nums := strings.Split(msg[s+1:e], ",")
		if len(nums) != 6 {
			return nil, fmt.Errorf("%w: malformed PASV reply %q", ErrFTPFast, msg)
		}
		p1, _ := strconv.Atoi(strings.TrimSpace(nums[4]))
		p2, _ := strconv.Atoi(strings.TrimSpace(nums[5]))
		port = p1*256 + p2
	}
	// Always dial the control host (NAT-safe), ignoring any advertised PASV address.
	d := net.Dialer{Timeout: c.cfg.timeout()}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(c.cfg.Host, strconv.Itoa(port)))
}

// startTransfer opens a data connection, issues optional REST and the transfer
// command, and returns the (TLS wrapped when PROT P) data connection after the
// 150/125 preliminary reply.
func (c *session) startTransfer(ctx context.Context, rest int64, format string, args ...any) (net.Conn, func(), error) {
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
		return nil, nil, newReplyError(code, msg)
	}
	var dc net.Conn = raw
	if c.dataProtected {
		tc := tls.Client(raw, c.tlsCfg)
		_ = tc.SetDeadline(time.Now().Add(c.cfg.timeout()))
		if err := tc.HandshakeContext(ctx); err != nil {
			cleanup()
			return nil, nil, wrapErr(ErrTLS, fmt.Errorf("data channel: %w", err))
		}
		_ = tc.SetDeadline(time.Time{})
		dc = tc
	}
	return dc, stop, nil
}

func (c *session) finishTransfer(ctx context.Context, okCodes ...int) error {
	code, msg, err := c.readReply(0)
	if ctx.Err() != nil {
		return abortErr(ctx)
	}
	if err != nil {
		return err
	}
	if slices.Contains(okCodes, code) {
		return nil
	}
	return newReplyError(code, msg)
}

func (c *session) storLine(ctx context.Context, rest int64, r io.Reader, format string, args ...any) error {
	dc, stop, err := c.startTransfer(ctx, rest, format, args...)
	if err != nil {
		if ctx.Err() != nil {
			return abortErr(ctx)
		}
		return err
	}
	defer stop()
	_, copyErr := io.Copy(dc, r)
	closeErr := dc.Close()
	finErr := c.finishTransfer(ctx, 226, 250)
	if ctx.Err() != nil {
		return abortErr(ctx)
	}
	if finErr != nil {
		return finErr
	}
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// stor uploads r to remotePath on a single data stream, starting at restOffset.
func (c *session) stor(ctx context.Context, remotePath string, restOffset int64, r io.Reader) error {
	return c.storLine(ctx, restOffset, r, "STOR %s", remotePath)
}

// retrRange downloads [offset, offset+length) of remotePath into w; length < 0 reads to EOF.
func (c *session) retrRange(ctx context.Context, remotePath string, offset, length int64, w io.Writer) (int64, error) {
	dc, stop, err := c.startTransfer(ctx, offset, "RETR %s", remotePath)
	if err != nil {
		if ctx.Err() != nil {
			return 0, abortErr(ctx)
		}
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
		return n, abortErr(ctx)
	}
	if copyErr != nil {
		return n, copyErr
	}
	if finErr != nil {
		return n, finErr
	}
	if length >= 0 && n != length {
		return n, fmt.Errorf("%w: short range read: got %d of %d bytes", ErrFTPFast, n, length)
	}
	return n, nil
}

func (c *session) readListing(ctx context.Context, verb, p string) ([]string, error) {
	var dc net.Conn
	var stop func()
	var err error
	if p == "" {
		dc, stop, err = c.startTransfer(ctx, 0, "%s", verb)
	} else {
		dc, stop, err = c.startTransfer(ctx, 0, "%s %s", verb, p)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, abortErr(ctx)
		}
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
	for _, l := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

func (c *session) pwd() (string, error) {
	msg, err := c.expect(257, "PWD")
	if err != nil {
		return "", err
	}
	if s, e := strings.Index(msg, `"`), strings.LastIndex(msg, `"`); s >= 0 && e > s {
		return msg[s+1 : e], nil
	}
	return "", fmt.Errorf("%w: malformed PWD reply %q", ErrFTPFast, msg)
}

func (c *session) size(p string) (int64, error) {
	msg, err := c.expect(213, "SIZE %s", p)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(msg)
	return strconv.ParseInt(fields[len(fields)-1], 10, 64)
}

func (c *session) mdtm(p string) (time.Time, error) {
	msg, err := c.expect(213, "MDTM %s", p)
	if err != nil {
		return time.Time{}, err
	}
	fields := strings.Fields(msg)
	return time.Parse("20060102150405", fields[len(fields)-1])
}

func (c *session) mkdirAll(p string) error {
	cur := ""
	if strings.HasPrefix(p, "/") {
		cur = "/"
	}
	var lastErr error
	for _, s := range strings.Split(strings.Trim(p, "/"), "/") {
		if s == "" {
			continue
		}
		if cur == "" || cur == "/" {
			cur += s
		} else {
			cur += "/" + s
		}
		_, lastErr = c.expect(257, "MKD %s", cur)
	}
	if lastErr != nil {
		// The final segment may already exist; confirm with a CWD round trip.
		if wd, perr := c.pwd(); perr == nil {
			if _, cerr := c.expect(250, "CWD %s", cur); cerr == nil {
				_, _ = c.expect(250, "CWD %s", wd)
				return nil
			}
		}
	}
	return lastErr
}

// mpInit starts (or idempotently resumes) a server side multipart upload.
func (c *session) mpInit(partSize, totalSize int64, remotePath string) (string, int64, error) {
	msg, err := c.expect(200, "SITE MPINIT %d %d %s", partSize, totalSize, remotePath)
	if err != nil {
		return "", 0, err
	}
	var id string
	actual := partSize
	for _, tok := range strings.Fields(msg) {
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
		return "", 0, fmt.Errorf("%w: MPINIT reply missing upload_id: %q", ErrFTPFast, msg)
	}
	return id, actual, nil
}

// mpPartStor arms part partNum with SITE MPPART and streams its bytes with STOR.
func (c *session) mpPartStor(ctx context.Context, uploadID string, partNum int, size int64, sha256Hex, remotePath string, r io.Reader) error {
	if _, err := c.expect(200, "SITE MPPART %s %d %d %s", uploadID, partNum, size, sha256Hex); err != nil {
		return err
	}
	return c.storLine(ctx, 0, r, "STOR %s", remotePath)
}

// mpComplete commits the multipart upload (may take a while for very large files).
func (c *session) mpComplete(uploadID string) error {
	code, msg, err := c.cmdT(0, "SITE MPCOMPLETE %s", uploadID)
	if err != nil {
		return err
	}
	if code != 200 {
		return newReplyError(code, msg)
	}
	return nil
}

// mpStatus returns the server's view of the active upload for remotePath, or nil if there is none.
func (c *session) mpStatus(remotePath string) (*MultipartStatus, error) {
	code, msg, err := c.cmd("SITE MPSTATUS %s", remotePath)
	if err != nil {
		return nil, err
	}
	if code == 450 {
		return nil, nil
	}
	if code != 200 {
		return nil, newReplyError(code, msg)
	}
	idx := strings.Index(msg, "{")
	if idx < 0 {
		return nil, fmt.Errorf("%w: MPSTATUS reply missing JSON: %q", ErrFTPFast, msg)
	}
	var rep MultipartStatus
	if err := json.Unmarshal([]byte(msg[idx:]), &rep); err != nil {
		return nil, fmt.Errorf("%w: decode MPSTATUS: %v", ErrFTPFast, err)
	}
	return &rep, nil
}

// mpAbort aborts the active upload for remotePath and returns its upload id.
func (c *session) mpAbort(remotePath string) (string, error) {
	code, msg, err := c.cmd("SITE MPABORT %s", remotePath)
	if err != nil {
		return "", err
	}
	if code == 450 {
		return "", ErrNoUpload
	}
	if code != 200 {
		return "", newReplyError(code, msg)
	}
	for _, tok := range strings.Fields(msg) {
		if after, ok := strings.CutPrefix(tok, "upload_id="); ok {
			return after, nil
		}
	}
	return "", nil
}

// close sends QUIT (best effort) and closes the control connection.
func (c *session) close() error {
	if c == nil {
		return nil
	}
	if !c.broken.Load() {
		_, _, _ = c.cmdT(2*time.Second, "QUIT")
	}
	return c.raw.Close()
}

// isPermanent reports errors that must never be retried.
func isPermanent(err error) bool {
	return errors.Is(err, ErrAuthentication) || errors.Is(err, ErrTLS) || errors.Is(err, ErrAborted)
}
