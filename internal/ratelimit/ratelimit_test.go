package ratelimit_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"ftpfast/internal/ratelimit"
)

func TestLimiterThrottleAndCancel(t *testing.T) {
	// Unlimited pass-through (0 bps)
	src := bytes.Repeat([]byte("A"), 256*1024)
	start := time.Now()
	r0 := ratelimit.WrapReader(context.Background(), bytes.NewReader(src), ratelimit.NewLimiter(0))
	out0, err := io.ReadAll(r0)
	if err != nil || len(out0) != len(src) {
		t.Fatalf("unlimited ReadAll err=%v len=%d", err, len(out0))
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatalf("unlimited limiter took too long: %v", time.Since(start))
	}

	// Throttled at 50,000 B/s over 100,000 B (~2s minus small initial burst >= 900ms)
	data := bytes.Repeat([]byte("B"), 100_000)
	lim := ratelimit.NewLimiter(50_000)
	t0 := time.Now()
	var sink bytes.Buffer
	w := ratelimit.WrapWriter(context.Background(), &sink, lim)
	n, err := io.Copy(w, bytes.NewReader(data))
	elapsed := time.Since(t0)
	if err != nil || n != int64(len(data)) {
		t.Fatalf("throttled Copy err=%v n=%d", err, n)
	}
	if elapsed < 900*time.Millisecond {
		t.Fatalf("throttled elapsed = %v, want >= 900ms", elapsed)
	}

	// Context cancellation during throttled read returns context.Canceled promptly
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	limSlow := ratelimit.NewLimiter(4096)
	rSlow := ratelimit.WrapReader(ctx, bytes.NewReader(bytes.Repeat([]byte("C"), 100_000)), limSlow)
	_, err = io.ReadAll(rSlow)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
}
