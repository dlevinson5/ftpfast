package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"ftpfast/internal/telemetry"
)

func TestLoggerJSONAndLevelFilter(t *testing.T) {
	var buf bytes.Buffer
	log := telemetry.NewLogger(&buf, "json", "info")
	log.Debug("ignored debug", "k", "v")
	log.Info("upload started", "upload_id", "mp-123", "part", 2)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSON log line, got %d: %q", len(lines), buf.String())
	}

	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("invalid JSON log: %v (%s)", err, lines[0])
	}
	if rec["level"] != "info" || rec["msg"] != "upload started" || rec["upload_id"] != "mp-123" {
		t.Fatalf("unexpected log fields: %+v", rec)
	}
	if _, ok := rec["ts"]; !ok {
		t.Fatalf("missing ts field in %+v", rec)
	}
}

func TestHealthzAndPrometheusMetrics(t *testing.T) {
	log := telemetry.NewLogger(io.Discard, "json", "error")
	m := telemetry.NewMetrics()
	m.SetActiveUploadsFunc(func() int { return 2 })
	m.IncActiveConnections()
	m.AddPartsUploaded(3)
	m.AddMultipartAborts(1)
	m.AddBytesTransferred("upload", 1024)
	m.AddBytesTransferred("download", 2048)

	srv, err := telemetry.StartHTTPServer("127.0.0.1:0", m, log)
	if err != nil {
		t.Fatalf("StartHTTPServer failed: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	baseURL := "http://" + srv.Addr()
	resp, err := http.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200 (%s)", resp.StatusCode, string(body))
	}
	var hz map[string]any
	if err := json.Unmarshal(body, &hz); err != nil {
		t.Fatalf("invalid /healthz JSON: %v", err)
	}
	if hz["status"] != "ok" {
		t.Fatalf("/healthz status field = %v, want ok", hz["status"])
	}

	mResp, err := http.Get(baseURL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics failed: %v", err)
	}
	mBodyBytes, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	mBody := string(mBodyBytes)
	for _, wantLine := range []string{
		"ftpfast_parts_uploaded_total 3",
		"ftpfast_multipart_aborts_total 1",
		"ftpfast_bytes_transferred_total 3072",
		"ftpfast_active_connections 1",
	} {
		if !strings.Contains(mBody, wantLine) {
			t.Fatalf("/metrics missing %q in:\n%s", wantLine, mBody)
		}
	}

	// Draining transitions /healthz to 503
	m.SetDraining(true)
	resp2, err := http.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz draining failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("draining /healthz status = %d, want 503", resp2.StatusCode)
	}
}
