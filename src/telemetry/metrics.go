package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// MetricsSnapshot captures a point-in-time read of all server telemetry counters.
type MetricsSnapshot struct {
	PartsUploaded     uint64
	MultipartAborts   uint64
	BytesUploaded     uint64
	BytesDownloaded   uint64
	BytesTotal        uint64
	ActiveConnections int64
	ActiveUploads     int
	Draining          bool
}

// Metrics holds lock-free atomic counters and gauges for ftpfastsrv.
type Metrics struct {
	startedAt         time.Time
	partsUploaded     atomic.Uint64
	multipartAborts   atomic.Uint64
	bytesUploaded     atomic.Uint64
	bytesDownloaded   atomic.Uint64
	activeConnections atomic.Int64
	draining          atomic.Bool

	mu              sync.RWMutex
	activeUploadsFn func() int
}

// NewMetrics allocates a zeroed Metrics collector.
func NewMetrics() *Metrics {
	return &Metrics{startedAt: time.Now()}
}

func (m *Metrics) AddPartsUploaded(n uint64)   { m.partsUploaded.Add(n) }
func (m *Metrics) AddMultipartAborts(n uint64) { m.multipartAborts.Add(n) }

func (m *Metrics) AddBytesTransferred(direction string, n uint64) {
	if direction == "download" {
		m.bytesDownloaded.Add(n)
	} else {
		m.bytesUploaded.Add(n)
	}
}

func (m *Metrics) IncActiveConnections()    { m.activeConnections.Add(1) }
func (m *Metrics) DecActiveConnections()    { m.activeConnections.Add(-1) }
func (m *Metrics) ActiveConnections() int64 { return m.activeConnections.Load() }
func (m *Metrics) SetDraining(d bool)       { m.draining.Store(d) }
func (m *Metrics) IsDraining() bool         { return m.draining.Load() }

func (m *Metrics) SetActiveUploadsFunc(fn func() int) {
	m.mu.Lock()
	m.activeUploadsFn = fn
	m.mu.Unlock()
}

func (m *Metrics) activeUploads() int {
	m.mu.RLock()
	fn := m.activeUploadsFn
	m.mu.RUnlock()
	if fn == nil {
		return 0
	}
	return fn()
}

func (m *Metrics) Snapshot() MetricsSnapshot {
	up := m.bytesUploaded.Load()
	down := m.bytesDownloaded.Load()
	return MetricsSnapshot{
		PartsUploaded:     m.partsUploaded.Load(),
		MultipartAborts:   m.multipartAborts.Load(),
		BytesUploaded:     up,
		BytesDownloaded:   down,
		BytesTotal:        up + down,
		ActiveConnections: m.activeConnections.Load(),
		ActiveUploads:     m.activeUploads(),
		Draining:          m.draining.Load(),
	}
}

// HTTPServer serves /healthz and /metrics.
type HTTPServer struct {
	addr string
	srv  *http.Server
}

// StartHTTPServer binds listenAddr synchronously and serves /healthz and /metrics.
func StartHTTPServer(listenAddr string, m *Metrics, log *Logger) (*HTTPServer, error) {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen telemetry %s: %w", listenAddr, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		snap := m.Snapshot()
		status := "ok"
		code := http.StatusOK
		if snap.Draining {
			status = "draining"
			code = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":             status,
			"active_connections": snap.ActiveConnections,
			"active_uploads":     snap.ActiveUploads,
			"uptime_seconds":     int64(time.Since(m.startedAt).Seconds()),
		})
	})

	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		snap := m.Snapshot()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintf(w, "# TYPE ftpfast_parts_uploaded_total counter\n")
		fmt.Fprintf(w, "ftpfast_parts_uploaded_total %d\n", snap.PartsUploaded)
		fmt.Fprintf(w, "# TYPE ftpfast_multipart_aborts_total counter\n")
		fmt.Fprintf(w, "ftpfast_multipart_aborts_total %d\n", snap.MultipartAborts)
		fmt.Fprintf(w, "# TYPE ftpfast_bytes_transferred_total counter\n")
		fmt.Fprintf(w, "ftpfast_bytes_transferred_total %d\n", snap.BytesTotal)
		fmt.Fprintf(w, "ftpfast_bytes_transferred_by_direction_total{direction=\"upload\"} %d\n", snap.BytesUploaded)
		fmt.Fprintf(w, "ftpfast_bytes_transferred_by_direction_total{direction=\"download\"} %d\n", snap.BytesDownloaded)
		fmt.Fprintf(w, "# TYPE ftpfast_active_connections gauge\n")
		fmt.Fprintf(w, "ftpfast_active_connections %d\n", snap.ActiveConnections)
		fmt.Fprintf(w, "# TYPE ftpfast_active_uploads gauge\n")
		fmt.Fprintf(w, "ftpfast_active_uploads %d\n", snap.ActiveUploads)
	})

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	hs := &HTTPServer{
		addr: ln.Addr().String(),
		srv:  httpSrv,
	}

	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			if log != nil {
				log.Error("telemetry server error", "err", err)
			}
		}
	}()
	return hs, nil
}

func (s *HTTPServer) Addr() string { return s.addr }

func (s *HTTPServer) Shutdown(ctx context.Context) error {
	if s == nil || s.srv == nil {
		return nil
	}
	return s.srv.Shutdown(ctx)
}
