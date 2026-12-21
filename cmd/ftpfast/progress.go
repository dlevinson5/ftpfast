package main

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const barWidth = 30

// newProgress returns a progress callback that renders a bar with percent, bytes,
// rate, elapsed time and ETA. On completion it prints the actual total time.
func newProgress(w io.Writer) func(done, total int64) {
	var mu sync.Mutex
	start := time.Now()
	var last time.Time
	return func(done, total int64) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if total <= 0 {
			return
		}
		finished := done >= total
		if !finished && now.Sub(last) < 100*time.Millisecond {
			return
		}
		last = now
		elapsed := now.Sub(start)
		rate := 0.0
		if elapsed > 0 {
			rate = float64(done) / elapsed.Seconds()
		}
		frac := float64(done) / float64(total)
		fill := int(frac * barWidth)
		if fill > barWidth {
			fill = barWidth
		}
		bar := strings.Repeat("#", fill) + strings.Repeat("-", barWidth-fill)
		eta := "--:--"
		if rate > 0 && !finished {
			eta = fmtDur(time.Duration(float64(total-done) / rate * float64(time.Second)))
		}
		fmt.Fprintf(w, "\r[%s] %5.1f%% %s/%s %s/s elapsed %s ETA %s\033[K",
			bar, frac*100, fmtBytes(float64(done)), fmtBytes(float64(total)), fmtBytes(rate), fmtDur(elapsed), eta)
		if finished {
			fmt.Fprintf(w, "\r[%s] 100.0%% %s in %s (%s/s)\033[K\n",
				strings.Repeat("#", barWidth), fmtBytes(float64(total)), fmtDur(elapsed), fmtBytes(rate))
			start = time.Now()
		}
	}
}

func fmtDur(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	s := int(d.Seconds())
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

func fmtBytes(b float64) string {
	const u = "KMGT"
	if b < 1024 {
		return fmt.Sprintf("%.0fB", b)
	}
	i := -1
	for b >= 1024 && i < len(u)-1 {
		b /= 1024
		i++
	}
	return fmt.Sprintf("%.1f%ciB", b, u[i])
}
