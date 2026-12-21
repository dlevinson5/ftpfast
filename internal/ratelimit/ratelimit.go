package ratelimit

import (
	"context"
	"io"
	"sync"
	"time"
)

// Limiter implements a thread-safe byte-rate token bucket.
type Limiter struct {
	bps    int64
	burst  float64
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

// NewLimiter returns a token-bucket Limiter capped at bytesPerSec (<= 0 disables throttling).
func NewLimiter(bytesPerSec int64) *Limiter {
	if bytesPerSec <= 0 {
		return nil
	}
	burst := float64(bytesPerSec) / 4.0
	if burst < 4096 {
		burst = 4096
	}
	if burst > 65536 {
		burst = 65536
	}
	if burst > float64(bytesPerSec) {
		burst = float64(bytesPerSec)
	}
	return &Limiter{
		bps:    bytesPerSec,
		burst:  burst,
		tokens: burst,
		last:   time.Now(),
	}
}

func (l *Limiter) waitN(ctx context.Context, n int) error {
	if l == nil || l.bps <= 0 || n <= 0 {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	elapsed := now.Sub(l.last).Seconds()
	if elapsed > 0 {
		l.tokens += elapsed * float64(l.bps)
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.last = now
	}
	l.tokens -= float64(n)
	var waitDur time.Duration
	if l.tokens < 0 {
		waitSec := (-l.tokens) / float64(l.bps)
		waitDur = time.Duration(waitSec * float64(time.Second))
	}
	l.mu.Unlock()

	if waitDur <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *Limiter) maxChunk(req int) int {
	if l == nil || l.bps <= 0 {
		return req
	}
	limit := max(int(l.burst), 1024)
	if req > limit {
		return limit
	}
	return req
}

type limitedReader struct {
	ctx context.Context
	r   io.Reader
	lim *Limiter
}

// WrapReader wraps r with per-stream token-bucket throttling if lim != nil.
func WrapReader(ctx context.Context, r io.Reader, lim *Limiter) io.Reader {
	if lim == nil || lim.bps <= 0 {
		return r
	}
	return &limitedReader{ctx: ctx, r: r, lim: lim}
}

func (lr *limitedReader) Read(p []byte) (int, error) {
	if err := lr.ctx.Err(); err != nil {
		return 0, err
	}
	chunk := lr.lim.maxChunk(len(p))
	n, err := lr.r.Read(p[:chunk])
	if n > 0 {
		if wErr := lr.lim.waitN(lr.ctx, n); wErr != nil {
			return n, wErr
		}
	}
	return n, err
}

type limitedWriter struct {
	ctx context.Context
	w   io.Writer
	lim *Limiter
}

// WrapWriter wraps w with per-stream token-bucket throttling if lim != nil.
func WrapWriter(ctx context.Context, w io.Writer, lim *Limiter) io.Writer {
	if lim == nil || lim.bps <= 0 {
		return w
	}
	return &limitedWriter{ctx: ctx, w: w, lim: lim}
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		if err := lw.ctx.Err(); err != nil {
			return total, err
		}
		chunk := lw.lim.maxChunk(len(p))
		if err := lw.lim.waitN(lw.ctx, chunk); err != nil {
			return total, err
		}
		n, err := lw.w.Write(p[:chunk])
		total += n
		if err != nil {
			return total, err
		}
		p = p[chunk:]
	}
	return total, nil
}
