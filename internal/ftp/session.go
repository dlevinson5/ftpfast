package ftp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ftpfast/internal/auth"
	"ftpfast/internal/config"
	"ftpfast/internal/ratelimit"
)

const (
	maxControlLineBytes  = 16 * 1024
	maxOversizeDrainSize = 64 * 1024
)

var (
	errLineTooLong = errors.New("control line exceeds maximum length")
	crlfSanitizer  = strings.NewReplacer("\r", " ", "\n", " ")
)

type armedMPPart struct {
	uploadID     string
	partNum      int
	expectedSize int64
	sha256Hex    string
}

type ftpCmd struct {
	verb string
	arg  string
}

type session struct {
	srv    *Server
	peerIP string

	stateMu  sync.Mutex
	conn     net.Conn
	pasvLn   *passiveListener
	portHost string
	portNum  int

	writeMu sync.Mutex

	lineAccum   []byte
	readScratch [4096]byte
	pendingCmds []*ftpCmd

	isTLS       bool
	pbszSet     bool
	protPrivate bool

	pendingUser string
	authed      bool
	user        config.UserConfig
	userRoot    string
	cwd         string

	transferType string
	restOffset   int64
	renameFrom   string
	armedPart    *armedMPPart
}

func newSession(srv *Server, conn net.Conn, peerIP string) *session {
	return &session{
		srv:          srv,
		peerIP:       peerIP,
		conn:         conn,
		cwd:          "/",
		transferType: "I",
	}
}

func (s *session) getConn() net.Conn {
	s.stateMu.Lock()
	c := s.conn
	s.stateMu.Unlock()
	return c
}

func (s *session) setConn(c net.Conn) {
	s.stateMu.Lock()
	s.conn = c
	s.stateMu.Unlock()
}

func (s *session) forceClose() {
	s.stateMu.Lock()
	pl := s.pasvLn
	s.pasvLn = nil
	s.portHost = ""
	s.portNum = 0
	c := s.conn
	s.stateMu.Unlock()

	if pl != nil {
		_ = pl.Close()
	}
	if c != nil {
		_ = c.Close()
	}
}

func (s *session) closeDataSetup() {
	s.stateMu.Lock()
	pl := s.pasvLn
	s.pasvLn = nil
	s.portHost = ""
	s.portNum = 0
	s.stateMu.Unlock()

	if pl != nil {
		_ = pl.Close()
	}
}

func (s *session) setPassiveListener(pl *passiveListener) {
	s.stateMu.Lock()
	old := s.pasvLn
	s.pasvLn = pl
	s.portHost = ""
	s.portNum = 0
	s.stateMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (s *session) takeDataEndpoint() (*passiveListener, string, int) {
	s.stateMu.Lock()
	pl := s.pasvLn
	s.pasvLn = nil
	host := s.portHost
	port := s.portNum
	s.portHost = ""
	s.portNum = 0
	s.stateMu.Unlock()
	return pl, host, port
}

func (s *session) setActivePort(host string, port int) {
	s.stateMu.Lock()
	old := s.pasvLn
	s.pasvLn = nil
	s.portHost = host
	s.portNum = port
	s.stateMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (s *session) reply(code int, format string, args ...any) {
	msg := crlfSanitizer.Replace(fmt.Sprintf(format, args...))
	c := s.getConn()
	s.writeMu.Lock()
	_, _ = fmt.Fprintf(c, "%03d %s\r\n", code, msg)
	s.writeMu.Unlock()
}

func (s *session) writeRaw(raw string) {
	c := s.getConn()
	s.writeMu.Lock()
	_, _ = io.WriteString(c, raw)
	s.writeMu.Unlock()
}

// readBoundedLine reads one '\n'-terminated control line up to maxControlLineBytes while
// preserving any partial read bytes in s.lineAccum across SetReadDeadline timeouts.
func (s *session) readBoundedLine() (string, error) {
	for {
		if idx := bytes.IndexByte(s.lineAccum, '\n'); idx >= 0 {
			if idx > maxControlLineBytes {
				s.lineAccum = append([]byte{}, s.lineAccum[idx+1:]...)
				return "", errLineTooLong
			}
			line := string(s.lineAccum[:idx+1])
			s.lineAccum = append(s.lineAccum[:0], s.lineAccum[idx+1:]...)
			return line, nil
		}
		if len(s.lineAccum) > maxControlLineBytes {
			return s.drainOversizedLine()
		}

		c := s.getConn()
		n, err := c.Read(s.readScratch[:])
		if n > 0 {
			s.lineAccum = append(s.lineAccum, s.readScratch[:n]...)
			if idx := bytes.IndexByte(s.lineAccum, '\n'); idx >= 0 {
				if idx > maxControlLineBytes {
					s.lineAccum = append([]byte{}, s.lineAccum[idx+1:]...)
					return "", errLineTooLong
				}
				line := string(s.lineAccum[:idx+1])
				s.lineAccum = append(s.lineAccum[:0], s.lineAccum[idx+1:]...)
				return line, nil
			}
			if len(s.lineAccum) > maxControlLineBytes {
				return s.drainOversizedLine()
			}
		}
		if err != nil {
			return "", err
		}
	}
}

func (s *session) drainOversizedLine() (string, error) {
	drained := len(s.lineAccum)
	s.lineAccum = s.lineAccum[:0]
	c := s.getConn()
	for drained < maxOversizeDrainSize {
		n, err := c.Read(s.readScratch[:])
		if n > 0 {
			drained += n
			if idx := bytes.IndexByte(s.readScratch[:n], '\n'); idx >= 0 {
				s.lineAccum = append(s.lineAccum[:0], s.readScratch[idx+1:n]...)
				return "", errLineTooLong
			}
		}
		if err != nil {
			return "", err
		}
	}
	// Peer sent > 64 KiB without a newline; close after error to prevent flood DoS.
	s.reply(500, "Command line too long")
	return "", io.EOF
}

func (s *session) serve() {
	defer s.forceClose()
	s.reply(220, "ftpfastd ready")

	for {
		var cmd *ftpCmd
		if len(s.pendingCmds) > 0 {
			cmd = s.pendingCmds[0]
			s.pendingCmds = s.pendingCmds[1:]
		} else {
			c := s.getConn()
			idle := s.srv.state.Load().cfg.IdleTimeoutDur
			if idle > 0 {
				_ = c.SetReadDeadline(time.Now().Add(idle))
			}
			line, err := s.readBoundedLine()
			_ = c.SetReadDeadline(time.Time{})
			if err != nil {
				if errors.Is(err, errLineTooLong) {
					s.reply(500, "Command line too long")
					continue
				}
				if isTimeoutErr(err) {
					s.reply(421, "Idle timeout")
				}
				return
			}
			cmd = parseCommandLine(line)
			if cmd == nil {
				continue
			}
		}

		quit, extras := s.dispatch(cmd)
		if len(extras) > 0 {
			s.pendingCmds = append(s.pendingCmds, extras...)
		}
		if quit {
			return
		}
	}
}

func parseCommandLine(raw string) *ftpCmd {
	cleaned := stripTelnetIAC([]byte(raw))
	line := strings.TrimRight(string(cleaned), "\r\n")
	line = strings.TrimLeft(line, " \t")
	if line == "" {
		return nil
	}
	verb, arg, hasSpace := strings.Cut(line, " ")
	if hasSpace {
		arg = strings.TrimLeft(arg, " ")
	}
	return &ftpCmd{
		verb: strings.ToUpper(verb),
		arg:  arg,
	}
}

func stripTelnetIAC(b []byte) []byte {
	out := make([]byte, 0, len(b))
	i := 0
	// A bare Telnet Data Mark (0xF2) can appear ONLY at byte 0 if OS OOB handling consumed 0xFF;
	// never strip 0xF2 inside command arguments where 0xF2 is a valid 4-byte UTF-8 lead byte!
	if len(b) > 0 && b[0] == 0xf2 {
		i = 1
	}
	for ; i < len(b); i++ {
		if b[i] == 0xff {
			if i+1 < len(b) {
				next := b[i+1]
				if next == 0xff {
					out = append(out, 0xff)
					i++
					continue
				}
				if next >= 0xfb && next <= 0xfe && i+2 < len(b) {
					i += 2
					continue
				}
				i++
				continue
			}
			continue
		}
		out = append(out, b[i])
	}
	return out
}

func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (s *session) dispatch(cmd *ftpCmd) (bool, []*ftpCmd) {
	st := s.srv.state.Load()

	switch cmd.verb {
	case "QUIT":
		s.reply(221, "Goodbye")
		return true, nil
	case "NOOP":
		s.reply(200, "NOOP ok")
		return false, nil
	case "SYST":
		s.reply(215, "UNIX Type: L8")
		return false, nil
	case "FEAT":
		var sb strings.Builder
		sb.WriteString("211-Features:\r\n")
		if st.tlsConfig != nil {
			sb.WriteString(" AUTH TLS\r\n PBSZ\r\n PROT\r\n")
		}
		sb.WriteString(" PASV\r\n EPSV\r\n SIZE\r\n MDTM\r\n REST STREAM\r\n UTF8\r\n TVFS\r\n")
		if st.cfg.Server.Extensions.MultipartAdvertise {
			sb.WriteString(" X-MP INIT;PART;COMPLETE;STATUS;ABORT\r\n")
		}
		sb.WriteString("211 End\r\n")
		s.writeRaw(sb.String())
		return false, nil
	case "OPTS":
		upper := strings.ToUpper(strings.TrimSpace(cmd.arg))
		if upper == "UTF8 ON" || upper == "UTF8" {
			s.reply(200, "UTF8 enabled")
		} else {
			s.reply(501, "Unsupported OPTS argument")
		}
		return false, nil
	case "AUTH":
		arg := strings.ToUpper(strings.TrimSpace(cmd.arg))
		if arg != "TLS" && arg != "SSL" {
			s.reply(504, "Unsupported AUTH mechanism")
			return false, nil
		}
		if st.tlsConfig == nil {
			s.reply(502, "TLS not configured")
			return false, nil
		}
		if s.isTLS {
			s.reply(503, "Already using TLS")
			return false, nil
		}
		s.reply(234, "Proceed with TLS negotiation")
		rawConn := s.getConn()
		tlsConn := tls.Server(rawConn, st.tlsConfig)
		_ = tlsConn.SetDeadline(time.Now().Add(15 * time.Second))
		if err := tlsConn.Handshake(); err != nil {
			return true, nil
		}
		_ = tlsConn.SetDeadline(time.Time{})
		s.setConn(tlsConn)
		s.lineAccum = s.lineAccum[:0]
		s.isTLS = true
		return false, nil
	case "PBSZ":
		if !s.isTLS {
			s.reply(503, "PBSZ requires AUTH TLS first")
			return false, nil
		}
		if strings.TrimSpace(cmd.arg) != "0" {
			s.reply(501, "PBSZ must be 0")
			return false, nil
		}
		s.pbszSet = true
		s.reply(200, "PBSZ=0")
		return false, nil
	case "PROT":
		if !s.isTLS {
			s.reply(503, "PROT requires AUTH TLS first")
			return false, nil
		}
		switch strings.ToUpper(strings.TrimSpace(cmd.arg)) {
		case "P":
			s.protPrivate = true
			s.reply(200, "Protection level set to Private")
		case "C":
			s.protPrivate = false
			if !st.cfg.Server.AllowPlaintextAuth {
				s.reply(200, "Protection level set to Clear (transfers require PROT P)")
			} else {
				s.reply(200, "Protection level set to Clear")
			}
		default:
			s.reply(536, "Unsupported PROT level")
		}
		return false, nil
	case "USER":
		if strings.TrimSpace(cmd.arg) == "" {
			s.reply(501, "Syntax error in USER")
			return false, nil
		}
		s.authed = false
		s.pendingUser = strings.TrimSpace(cmd.arg)
		s.reply(331, "Password required for %s", s.pendingUser)
		return false, nil
	case "PASS":
		if !s.isTLS && !st.cfg.Server.AllowPlaintextAuth {
			s.pendingUser = ""
			s.reply(530, "TLS required (use AUTH TLS before PASS)")
			return false, nil
		}
		if s.pendingUser == "" {
			s.reply(503, "Login with USER first")
			return false, nil
		}
		u, exists := st.users[s.pendingUser]
		if !exists {
			s.pendingUser = ""
			s.reply(530, "Login incorrect")
			return false, nil
		}
		// Bounded Argon2id verification semaphore prevents unauthenticated OOM DoS
		select {
		case s.srv.authSem <- struct{}{}:
		case <-s.srv.serverCtx.Done():
			return true, nil
		}
		ok, err := auth.VerifyPassword(cmd.arg, u.PasswordHash)
		<-s.srv.authSem
		if err != nil || !ok {
			s.pendingUser = ""
			s.reply(530, "Login incorrect")
			return false, nil
		}
		uRoot, _, _, err := s.srv.backend.ResolvePath(st.cfg.Storage.RootDir, u.HomeDir, "/", "/")
		if err != nil {
			s.reply(530, "Account storage misconfigured")
			return false, nil
		}
		if !u.ReadOnly {
			_ = os.MkdirAll(uRoot, 0o755)
		}
		s.user = u
		s.userRoot = uRoot
		s.cwd = "/"
		s.authed = true
		s.pendingUser = ""
		s.reply(230, "User logged in")
		return false, nil
	case "ABOR":
		s.closeDataSetup()
		s.armedPart = nil
		s.restOffset = 0
		s.reply(226, "Abort successful")
		return false, nil
	}

	if !s.authed {
		s.reply(530, "Please login with USER and PASS")
		return false, nil
	}

	switch cmd.verb {
	case "TYPE":
		tArg := strings.ToUpper(strings.TrimSpace(cmd.arg))
		if tArg == "I" || tArg == "L 8" {
			s.transferType = "I"
			s.reply(200, "Type set to I")
		} else if tArg == "A" || tArg == "A N" {
			s.transferType = "A"
			s.reply(200, "Type set to A")
		} else {
			s.reply(504, "Unsupported TYPE")
		}
	case "PWD", "XPWD":
		s.reply(257, "%q is the current directory", s.cwd)
	case "CWD":
		_, vPath, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil {
			s.reply(550, "Access denied")
			return false, nil
		}
		info, err := os.Stat(fsPath)
		if err != nil || !info.IsDir() {
			s.reply(550, "Directory not found")
			return false, nil
		}
		s.cwd = vPath
		s.reply(250, "Directory changed to %s", vPath)
	case "CDUP":
		parent := path.Dir(s.cwd)
		if parent == "." || parent == "" {
			parent = "/"
		}
		s.cwd = parent
		s.reply(250, "Directory changed to %s", s.cwd)
	case "MKD", "XMKD":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return false, nil
		}
		_, vPath, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil || vPath == "/" {
			s.reply(550, "Access denied")
			return false, nil
		}
		if err := os.MkdirAll(fsPath, 0o755); err != nil {
			s.reply(550, "Create directory failed")
			return false, nil
		}
		s.reply(257, "%q created", vPath)
	case "RMD", "XRMD":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return false, nil
		}
		_, vPath, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil || vPath == "/" {
			s.reply(550, "Access denied")
			return false, nil
		}
		info, err := os.Lstat(fsPath)
		if err != nil || !info.IsDir() {
			s.reply(550, "Directory not found")
			return false, nil
		}
		if err := os.Remove(fsPath); err != nil {
			s.reply(550, "Remove directory failed")
			return false, nil
		}
		s.reply(250, "Directory removed")
	case "DELE":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return false, nil
		}
		_, vPath, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil || vPath == "/" {
			s.reply(550, "Access denied")
			return false, nil
		}
		info, err := os.Lstat(fsPath)
		if err != nil || info.IsDir() {
			s.reply(550, "File not found")
			return false, nil
		}
		if err := os.Remove(fsPath); err != nil {
			s.reply(550, "Delete failed")
			return false, nil
		}
		s.reply(250, "File deleted")
	case "RNFR":
		s.renameFrom = ""
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return false, nil
		}
		_, vPath, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil || vPath == "/" {
			s.reply(550, "Access denied")
			return false, nil
		}
		if _, err := os.Lstat(fsPath); err != nil {
			s.reply(550, "File not found")
			return false, nil
		}
		s.renameFrom = fsPath
		s.reply(350, "Ready for RNTO")
	case "RNTO":
		from := s.renameFrom
		s.renameFrom = ""
		if from == "" {
			s.reply(503, "RNFR required first")
			return false, nil
		}
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return false, nil
		}
		_, vPath, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil || vPath == "/" {
			s.reply(550, "Access denied")
			return false, nil
		}
		if _, err := os.Lstat(fsPath); err == nil {
			s.reply(550, "Destination exists")
			return false, nil
		}
		if err := os.Rename(from, fsPath); err != nil {
			s.reply(550, "Rename failed")
			return false, nil
		}
		s.reply(250, "Rename successful")
	case "SIZE":
		_, _, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil {
			s.reply(550, "Access denied")
			return false, nil
		}
		info, err := os.Stat(fsPath)
		if err != nil || info.IsDir() {
			s.reply(550, "File not found")
			return false, nil
		}
		s.reply(213, "%d", info.Size())
	case "MDTM":
		_, _, fsPath, err := s.resolvePath(st, cmd.arg)
		if err != nil {
			s.reply(550, "Access denied")
			return false, nil
		}
		info, err := os.Stat(fsPath)
		if err != nil || info.IsDir() {
			s.reply(550, "File not found")
			return false, nil
		}
		s.reply(213, "%s", info.ModTime().UTC().Format("20060102150405"))
	case "REST":
		off, err := strconv.ParseInt(strings.TrimSpace(cmd.arg), 10, 64)
		if err != nil || off < 0 {
			s.reply(501, "Invalid REST offset")
			return false, nil
		}
		s.restOffset = off
		s.reply(350, "Restarting at %d", off)
	case "PASV":
		if !s.checkDataSecurity(st) {
			return false, nil
		}
		localIP := extractIP(s.getConn().LocalAddr())
		pl, err := s.srv.portPool.Listen(localIP)
		if err != nil {
			s.reply(425, "Cannot open passive listener")
			return false, nil
		}
		advIP := localIP
		if st.cfg.Server.Passive.NATPublicIP != "" {
			advIP = st.cfg.Server.Passive.NATPublicIP
		}
		tuple, err := formatPASVAddr(advIP, pl.port)
		if err != nil {
			_ = pl.Close()
			s.reply(522, "%s", err.Error())
			return false, nil
		}
		s.setPassiveListener(pl)
		s.reply(227, "Entering Passive Mode %s", tuple)
	case "EPSV":
		if !s.checkDataSecurity(st) {
			return false, nil
		}
		trimmed := strings.TrimSpace(cmd.arg)
		if trimmed != "" && trimmed != "1" && trimmed != "2" && !strings.EqualFold(trimmed, "ALL") {
			s.reply(522, "Network protocol not supported")
			return false, nil
		}
		if strings.EqualFold(trimmed, "ALL") {
			s.reply(200, "EPSV ALL ok")
			return false, nil
		}
		localIP := extractIP(s.getConn().LocalAddr())
		pl, err := s.srv.portPool.Listen(localIP)
		if err != nil {
			s.reply(425, "Cannot open passive listener")
			return false, nil
		}
		s.setPassiveListener(pl)
		s.reply(229, "Entering Extended Passive Mode (|||%d|)", pl.port)
	case "PORT":
		if !s.checkDataSecurity(st) {
			return false, nil
		}
		ip, port, err := parsePORTArg(cmd.arg)
		if err != nil {
			s.reply(501, "Invalid PORT command")
			return false, nil
		}
		if ip != s.peerIP && !(isLoopbackIP(ip) && isLoopbackIP(s.peerIP)) {
			s.reply(504, "PORT address must match control peer")
			return false, nil
		}
		s.setActivePort(ip, port)
		s.reply(200, "PORT command successful")
	case "LIST", "NLST":
		return false, s.handleList(st, cmd.verb == "NLST", cmd.arg)
	case "STOR":
		return false, s.handleStor(st, cmd.arg)
	case "RETR":
		return false, s.handleRetr(st, cmd.arg)
	case "SITE":
		s.handleSite(st, cmd.arg)
	default:
		s.reply(502, "Command not implemented")
	}
	return false, nil
}

func (s *session) checkDataSecurity(st *runtimeState) bool {
	if !st.cfg.Server.AllowPlaintextAuth && (!s.isTLS || !s.protPrivate) {
		s.reply(521, "Data connection requires AUTH TLS and PROT P")
		return false
	}
	return true
}

func (s *session) resolvePath(st *runtimeState, arg string) (string, string, string, error) {
	if strings.TrimSpace(arg) == "" {
		arg = "."
	}
	return s.srv.backend.ResolvePath(st.cfg.Storage.RootDir, s.user.HomeDir, s.cwd, arg)
}

func (s *session) openDataConn(ctx context.Context, st *runtimeState) (net.Conn, error) {
	if !s.checkDataSecurity(st) {
		return nil, fmt.Errorf("PROT P required")
	}
	var dataTLS *tls.Config
	if s.isTLS && s.protPrivate {
		dataTLS = st.tlsConfig
	}
	idle := st.cfg.IdleTimeoutDur
	pl, portHost, portNum := s.takeDataEndpoint()
	if pl != nil {
		return pl.AcceptData(ctx, s.peerIP, dataTLS, idle)
	}
	if portHost != "" && portNum > 0 {
		addr := net.JoinHostPort(portHost, strconv.Itoa(portNum))
		dialer := net.Dialer{Timeout: 15 * time.Second}
		rawConn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		if dataTLS != nil {
			tc := tls.Server(rawConn, dataTLS)
			_ = tc.SetDeadline(time.Now().Add(15 * time.Second))
			if err := tc.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				return nil, err
			}
			_ = tc.SetDeadline(time.Time{})
			return wrapIdleDeadlineConn(tc, idle), nil
		}
		return wrapIdleDeadlineConn(rawConn, idle), nil
	}
	return nil, fmt.Errorf("use PASV, EPSV, or PORT first")
}

// runWithABORWatcher executes fn while continuously watching the control socket for ABOR.
// Partial control reads are retained in s.lineAccum across read deadlines, blank/telnet-only lines
// do not terminate watching, and completion vs ABOR is synchronized under mutex.
func (s *session) runWithABORWatcher(dataConn net.Conn, fn func(ctx context.Context) error) (aborted bool, queued []*ftpCmd, fnErr error) {
	xferCtx, cancel := context.WithCancel(s.srv.serverCtx)
	defer cancel()

	var aborMu sync.Mutex
	var fnDone bool
	var wasAborted bool
	var extra []*ftpCmd
	watchDone := make(chan struct{})

	ctrlConn := s.getConn()
	_ = ctrlConn.SetReadDeadline(time.Time{})

	go func() {
		defer close(watchDone)
		for {
			line, err := s.readBoundedLine()
			if err != nil {
				if errors.Is(err, errLineTooLong) {
					s.reply(500, "Command line too long")
					continue
				}
				return
			}
			c := parseCommandLine(line)
			if c == nil {
				// Blank or telnet-IAC-only line (e.g., \xff\xf4\xff\xf2\r\n): keep watching for ABOR!
				continue
			}
			aborMu.Lock()
			if c.verb == "ABOR" && !fnDone {
				wasAborted = true
				aborMu.Unlock()
				cancel()
				_ = dataConn.Close()
				return
			}
			extra = append(extra, c)
			doneNow := fnDone
			aborMu.Unlock()
			if doneNow {
				return
			}
		}
	}()

	fnErr = fn(xferCtx)
	_ = dataConn.Close()

	aborMu.Lock()
	fnDone = true
	aborMu.Unlock()

	_ = ctrlConn.SetReadDeadline(time.Now())
	<-watchDone
	_ = ctrlConn.SetReadDeadline(time.Time{})

	aborMu.Lock()
	aborted = wasAborted
	queued = extra
	aborMu.Unlock()
	return aborted, queued, fnErr
}

func (s *session) handleList(st *runtimeState, namesOnly bool, rawArg string) []*ftpCmd {
	target := strings.TrimSpace(rawArg)
	for strings.HasPrefix(target, "-") {
		_, rest, ok := strings.Cut(target, " ")
		if ok {
			target = strings.TrimSpace(rest)
		} else {
			target = ""
			break
		}
	}
	_, _, fsPath, err := s.resolvePath(st, target)
	if err != nil {
		s.closeDataSetup()
		s.reply(550, "Access denied")
		return nil
	}

	info, err := os.Stat(fsPath)
	if err != nil {
		s.closeDataSetup()
		s.reply(550, "Path not found")
		return nil
	}

	s.reply(150, "Opening data connection for directory listing")
	dc, err := s.openDataConn(s.srv.serverCtx, st)
	if err != nil {
		s.reply(425, "Cannot open data connection")
		return nil
	}

	aborted, pending, listErr := s.runWithABORWatcher(dc, func(ctx context.Context) error {
		var entries []os.FileInfo
		if info.IsDir() {
			dirEntries, err := os.ReadDir(fsPath)
			if err != nil {
				return err
			}
			for _, de := range dirEntries {
				if strings.HasPrefix(de.Name(), ".ftpfast-commit-") {
					continue
				}
				fi, err := de.Info()
				if err == nil {
					entries = append(entries, fi)
				}
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		} else {
			entries = []os.FileInfo{info}
		}

		var out strings.Builder
		for _, fi := range entries {
			if namesOnly {
				out.WriteString(fi.Name())
				out.WriteString("\r\n")
			} else {
				perm := "-rw-r--r--"
				if fi.IsDir() {
					perm = "drwxr-xr-x"
				}
				fmt.Fprintf(&out, "%s 1 ftp ftp %12d %s %s\r\n",
					perm, fi.Size(), fi.ModTime().UTC().Format("Jan _2 15:04"), fi.Name())
			}
		}
		_, wErr := io.WriteString(dc, out.String())
		return wErr
	})

	if aborted {
		s.reply(426, "Transfer aborted")
		s.reply(226, "Abort successful")
		return pending
	}
	if listErr != nil {
		s.reply(451, "Listing failed")
		return pending
	}
	s.reply(226, "Directory send OK")
	return pending
}

func (s *session) handleStor(st *runtimeState, arg string) []*ftpCmd {
	armed := s.armedPart
	s.armedPart = nil
	rest := s.restOffset
	s.restOffset = 0

	if s.user.ReadOnly {
		s.closeDataSetup()
		s.reply(550, "Permission denied (read-only)")
		return nil
	}
	if strings.TrimSpace(arg) == "" && armed == nil {
		s.closeDataSetup()
		s.reply(501, "Missing filename")
		return nil
	}

	var vPath, fsPath string
	if armed == nil {
		var err error
		_, vPath, fsPath, err = s.resolvePath(st, arg)
		if err != nil || vPath == "/" {
			s.closeDataSetup()
			s.reply(550, "Access denied")
			return nil
		}
	}

	s.reply(150, "Opening binary mode data connection")
	dc, err := s.openDataConn(s.srv.serverCtx, st)
	if err != nil {
		s.reply(425, "Cannot open data connection")
		return nil
	}

	lim := ratelimit.NewLimiter(s.user.MaxUploadBPS)
	var storedDigest string
	aborted, pending, xferErr := s.runWithABORWatcher(dc, func(ctx context.Context) error {
		src := ratelimit.WrapReader(ctx, dc, lim)
		if armed != nil {
			rec, wErr := s.srv.backend.WritePart(ctx, s.user.Username, armed.uploadID, armed.partNum, armed.expectedSize, armed.sha256Hex, src)
			if wErr != nil {
				return wErr
			}
			storedDigest = rec.Digest
			return nil
		}
		_, sErr := s.srv.backend.StreamUpload(ctx, s.user.Username, vPath, fsPath, rest, src)
		return sErr
	})

	if aborted {
		s.reply(426, "Transfer aborted")
		s.reply(226, "Abort successful")
		return pending
	}
	if xferErr != nil {
		s.srv.log.Warn("STOR failed", "user", s.user.Username, "path", vPath, "err", xferErr)
		s.reply(550, "Upload failed: %s", sanitizeBackendError(xferErr))
		return pending
	}
	if armed != nil {
		s.reply(226, "Part %d stored (%s)", armed.partNum, storedDigest)
	} else {
		s.reply(226, "Transfer complete")
	}
	return pending
}

func (s *session) handleRetr(st *runtimeState, arg string) []*ftpCmd {
	rest := s.restOffset
	s.restOffset = 0

	_, _, fsPath, err := s.resolvePath(st, arg)
	if err != nil {
		s.closeDataSetup()
		s.reply(550, "Access denied")
		return nil
	}
	info, err := os.Stat(fsPath)
	if err != nil || info.IsDir() {
		s.closeDataSetup()
		s.reply(550, "File not found")
		return nil
	}

	s.reply(150, "Opening binary mode data connection for %s (%d bytes)", path.Base(arg), info.Size())
	dc, err := s.openDataConn(s.srv.serverCtx, st)
	if err != nil {
		s.reply(425, "Cannot open data connection")
		return nil
	}

	lim := ratelimit.NewLimiter(s.user.MaxDownloadBPS)
	aborted, pending, dlErr := s.runWithABORWatcher(dc, func(ctx context.Context) error {
		dst := ratelimit.WrapWriter(ctx, dc, lim)
		_, err := s.srv.backend.StreamDownload(ctx, fsPath, rest, dst)
		return err
	})

	if aborted {
		s.reply(426, "Transfer aborted")
		s.reply(226, "Abort successful")
		return pending
	}
	if dlErr != nil {
		s.reply(426, "Connection closed; transfer aborted")
		return pending
	}
	s.reply(226, "Transfer complete")
	return pending
}

func (s *session) handleSite(st *runtimeState, rawArg string) {
	subVerb, rest, _ := strings.Cut(strings.TrimLeft(rawArg, " "), " ")
	subVerb = strings.ToUpper(subVerb)
	rest = strings.TrimLeft(rest, " ")

	if !st.cfg.Server.Extensions.MultipartAdvertise && strings.HasPrefix(subVerb, "MP") {
		s.reply(502, "X-MP extension disabled")
		return
	}

	switch subVerb {
	case "MPINIT":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return
		}
		toks, ok := splitLeadingFields(rest, 2)
		if !ok || strings.TrimSpace(toks[2]) == "" {
			s.reply(501, "Usage: SITE MPINIT <part_size> <total_size> <path>")
			return
		}
		partSize, err1 := strconv.ParseInt(toks[0], 10, 64)
		totalSize, err2 := strconv.ParseInt(toks[1], 10, 64)
		if err1 != nil || err2 != nil || totalSize < 0 {
			s.reply(501, "Invalid part_size or total_size")
			return
		}
		_, vPath, fsPath, err := s.resolvePath(st, toks[2])
		if err != nil || vPath == "/" {
			s.reply(550, "Access denied")
			return
		}
		mf, err := s.srv.backend.InitUpload(s.user.Username, vPath, fsPath, partSize, totalSize)
		if err != nil {
			s.srv.log.Warn("MPINIT failed", "user", s.user.Username, "path", vPath, "err", err)
			s.reply(550, "MPINIT failed: %s", sanitizeBackendError(err))
			return
		}
		s.reply(200, "MPINIT upload_id=%s part_size=%d total_size=%d", mf.UploadID, mf.PartSize, mf.TotalSize)

	case "MPPART":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return
		}
		fields := strings.Fields(rest)
		if len(fields) != 4 {
			s.reply(501, "Usage: SITE MPPART <upload_id> <part_number> <expected_size> <sha256_hex>")
			return
		}
		partNum, err1 := strconv.Atoi(fields[1])
		expSize, err2 := strconv.ParseInt(fields[2], 10, 64)
		if err1 != nil || err2 != nil || partNum < 1 || expSize < 0 {
			s.reply(501, "Invalid part_number or expected_size")
			return
		}
		if err := s.srv.backend.ValidatePart(s.user.Username, fields[0], partNum, expSize); err != nil {
			s.reply(550, "MPPART rejected: %s", sanitizeBackendError(err))
			return
		}
		s.armedPart = &armedMPPart{
			uploadID:     fields[0],
			partNum:      partNum,
			expectedSize: expSize,
			sha256Hex:    fields[3],
		}
		s.reply(200, "MPPART armed upload_id=%s part=%d", fields[0], partNum)

	case "MPCOMPLETE":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return
		}
		uploadID := strings.TrimSpace(rest)
		if uploadID == "" {
			s.reply(501, "Usage: SITE MPCOMPLETE <upload_id>")
			return
		}
		sz, digest, err := s.srv.backend.CompleteUpload(s.srv.serverCtx, s.user.Username, uploadID)
		if err != nil {
			s.srv.log.Warn("MPCOMPLETE failed", "user", s.user.Username, "upload_id", uploadID, "err", err)
			s.reply(550, "MPCOMPLETE failed: %s", sanitizeBackendError(err))
			return
		}
		s.reply(200, "MPCOMPLETE upload_id=%s size=%d sha256=%s", uploadID, sz, digest)

	case "MPSTATUS":
		if strings.TrimSpace(rest) == "" {
			s.reply(501, "Usage: SITE MPSTATUS <path>")
			return
		}
		_, vPath, _, err := s.resolvePath(st, rest)
		if err != nil {
			s.reply(550, "Access denied")
			return
		}
		rep, err := s.srv.backend.Status(s.user.Username, vPath)
		if err != nil {
			s.reply(450, "No active multipart upload for path")
			return
		}
		b, _ := json.Marshal(rep)
		s.reply(200, "MPSTATUS %s", string(b))

	case "MPABORT":
		if s.user.ReadOnly {
			s.reply(550, "Permission denied (read-only)")
			return
		}
		target := strings.TrimSpace(rest)
		if target == "" {
			s.reply(501, "Usage: SITE MPABORT <path>")
			return
		}
		lookup := target
		if !strings.HasPrefix(target, "upload_id=") {
			_, vPath, _, err := s.resolvePath(st, target)
			if err != nil {
				s.reply(550, "Access denied")
				return
			}
			lookup = vPath
		}
		uploadID, err := s.srv.backend.Abort(s.user.Username, lookup)
		if err != nil {
			s.reply(450, "No active multipart upload for path")
			return
		}
		s.reply(200, "MPABORT aborted upload_id=%s", uploadID)

	default:
		s.reply(502, "Unsupported SITE command")
	}
}

func sanitizeBackendError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, safe := range []string{
		"part digest or size mismatch",
		"incomplete multipart upload parts",
		"no active multipart upload for path",
		"invalid restart offset",
		"invalid part_number",
	} {
		if strings.Contains(msg, safe) {
			return safe
		}
	}
	return "storage operation failed"
}

func splitLeadingFields(s string, count int) ([]string, bool) {
	out := make([]string, 0, count+1)
	cur := strings.TrimLeft(s, " ")
	for range count {
		idx := strings.IndexByte(cur, ' ')
		if idx <= 0 {
			return nil, false
		}
		out = append(out, cur[:idx])
		cur = strings.TrimLeft(cur[idx+1:], " ")
	}
	out = append(out, cur)
	return out, true
}
