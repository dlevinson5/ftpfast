package ftp

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"ftpfast/internal/config"
	"ftpfast/internal/manifest"
	"ftpfast/internal/telemetry"
)

// ErrAuthFailed is returned by client/server auth routines on credential or TLS policy rejection.
var ErrAuthFailed = errors.New("ftp authentication failed")

// MultipartBackend decouples internal/ftp from internal/multipart so package imports remain acyclic.
type MultipartBackend interface {
	ResolvePath(rootDir, homeDir, cwd, arg string) (userRoot, virtualPath, fsPath string, err error)
	ActiveUploadsCount() int
	InitUpload(user, virtualPath, destFSPath string, partSize, totalSize int64) (*manifest.Manifest, error)
	ValidatePart(user, uploadID string, partNum int, expectedSize int64) error
	WritePart(ctx context.Context, user, uploadID string, partNum int, expectedSize int64, expectedSHA256Hex string, r io.Reader) (manifest.PartRecord, error)
	CompleteUpload(ctx context.Context, user, uploadID string) (totalSize int64, finalSHA256Hex string, err error)
	StreamUpload(ctx context.Context, user, virtualPath, destFSPath string, restOffset int64, r io.Reader) (int64, error)
	Status(user, virtualPath string) (*manifest.StatusReport, error)
	Abort(user, virtualPathOrID string) (uploadID string, err error)
	StreamDownload(ctx context.Context, fsPath string, restOffset int64, w io.Writer) (int64, error)
}

type runtimeState struct {
	cfg       *config.ServerConfig
	users     map[string]config.UserConfig
	tlsConfig *tls.Config
}

// Server implements an explicit-FTPS/FTP control & data plane backed by MultipartBackend.
type Server struct {
	backend   MultipartBackend
	metrics   *telemetry.Metrics
	log       *telemetry.Logger
	portPool  *PortPool
	ticketKey [32]byte
	authSem   chan struct{}

	state atomic.Pointer[runtimeState]

	ln        net.Listener
	serverCtx context.Context
	cancelCtx context.CancelFunc

	connMu   sync.Mutex
	totalCon int
	ipConns  map[string]int
	sessions map[*session]struct{}
	closed   bool

	wg sync.WaitGroup
}

// NewServer validates configuration, loads TLS certificates (when configured), and prepares the FTP server.
func NewServer(cfg *config.ServerConfig, backend MultipartBackend, m *telemetry.Metrics, log *telemetry.Logger) (*Server, error) {
	if cfg == nil {
		return nil, fmt.Errorf("nil server config")
	}
	if backend == nil {
		return nil, fmt.Errorf("nil multipart backend")
	}
	if m == nil {
		m = telemetry.NewMetrics()
	}
	if log == nil {
		log = telemetry.NewLogger(io.Discard, "json", "error")
	}

	var ticketKey [32]byte
	if _, err := rand.Read(ticketKey[:]); err != nil {
		return nil, fmt.Errorf("init TLS ticket key: %w", err)
	}

	st, err := buildRuntimeState(cfg, ticketKey)
	if err != nil {
		return nil, err
	}

	authConcurrency := max(runtime.GOMAXPROCS(0), 4)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		backend:   backend,
		metrics:   m,
		log:       log,
		portPool:  newPortPool(cfg.Server.Passive.PortMin, cfg.Server.Passive.PortMax),
		ticketKey: ticketKey,
		authSem:   make(chan struct{}, authConcurrency),
		serverCtx: ctx,
		cancelCtx: cancel,
		ipConns:   make(map[string]int),
		sessions:  make(map[*session]struct{}),
	}
	s.state.Store(st)
	return s, nil
}

func buildRuntimeState(cfg *config.ServerConfig, ticketKey [32]byte) (*runtimeState, error) {
	users := make(map[string]config.UserConfig, len(cfg.Users))
	for _, u := range cfg.Users {
		users[u.Username] = u
	}
	var tlsCfg *tls.Config
	if cfg.Server.TLS.CertFile != "" || cfg.Server.TLS.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load TLS keypair: %w", err)
		}
		tlsCfg = &tls.Config{
			MinVersion:   cfg.TLSMinVersionVal,
			Certificates: []tls.Certificate{cert},
		}
		tlsCfg.SetSessionTicketKeys([][32]byte{ticketKey})
	} else if !cfg.Server.AllowPlaintextAuth {
		return nil, fmt.Errorf("tls.cert_file and tls.key_file are required when allow_plaintext_auth is false")
	}
	return &runtimeState{
		cfg:       cfg,
		users:     users,
		tlsConfig: tlsCfg,
	}, nil
}

// Start binds the configured TCP listen address and accepts connections asynchronously.
func (s *Server) Start() error {
	st := s.state.Load()
	ln, err := net.Listen("tcp", st.cfg.Server.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", st.cfg.Server.ListenAddr, err)
	}
	s.ln = ln
	s.wg.Go(func() {
		s.acceptLoop(ln)
	})
	return nil
}

// Addr returns the bound control listener address.
func (s *Server) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Reload atomically updates users, TLS certificates/min_version, rate limits, and feature flags (SIGHUP).
func (s *Server) Reload(cfg *config.ServerConfig) error {
	st, err := buildRuntimeState(cfg, s.ticketKey)
	if err != nil {
		return err
	}
	s.state.Store(st)
	s.log.Info("reloaded server configuration", "users", len(st.users), "tls_enabled", st.tlsConfig != nil)
	return nil
}

// Shutdown stops accepting new connections and waits for active sessions to drain until ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	s.metrics.SetDraining(true)
	s.connMu.Lock()
	s.closed = true
	ln := s.ln
	s.connMu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.cancelCtx()
		return nil
	case <-ctx.Done():
		s.cancelCtx()
		s.connMu.Lock()
		active := make([]*session, 0, len(s.sessions))
		for sess := range s.sessions {
			active = append(active, sess)
		}
		s.connMu.Unlock()
		for _, sess := range active {
			sess.forceClose()
		}
		<-done
		return ctx.Err()
	}
}

func (s *Server) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.connMu.Lock()
			closed := s.closed
			s.connMu.Unlock()
			if closed {
				return
			}
			continue
		}

		st := s.state.Load()
		ip := extractIP(conn.RemoteAddr())

		s.connMu.Lock()
		if s.closed ||
			(st.cfg.Server.MaxConnections > 0 && s.totalCon >= st.cfg.Server.MaxConnections) ||
			(st.cfg.Server.MaxConnectionsPerIP > 0 && s.ipConns[ip] >= st.cfg.Server.MaxConnectionsPerIP) {
			s.connMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.WriteString(conn, "421 Too many connections, try again later\r\n")
			_ = conn.Close()
			continue
		}
		s.totalCon++
		s.ipConns[ip]++
		sess := newSession(s, conn, ip)
		s.sessions[sess] = struct{}{}
		s.connMu.Unlock()

		s.metrics.IncActiveConnections()
		s.wg.Go(func() {
			defer func() {
				s.metrics.DecActiveConnections()
				s.connMu.Lock()
				s.totalCon--
				s.ipConns[ip]--
				if s.ipConns[ip] <= 0 {
					delete(s.ipConns, ip)
				}
				delete(s.sessions, sess)
				s.connMu.Unlock()
			}()
			sess.serve()
		})
	}
}
