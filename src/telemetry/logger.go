package telemetry

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

type logLevel int

const (
	levelDebug logLevel = iota
	levelInfo
	levelWarn
	levelError
)

func parseLevel(s string) logLevel {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return levelDebug
	case "warn", "warning":
		return levelWarn
	case "error":
		return levelError
	default:
		return levelInfo
	}
}

// Logger emits structured JSON or plain-text level-filtered log records.
type Logger struct {
	mu     sync.Mutex
	out    io.Writer
	json   bool
	minLvl logLevel
}

// NewLogger constructs a thread-safe Logger writing to out (defaults to os.Stderr if nil).
func NewLogger(out io.Writer, format, level string) *Logger {
	if out == nil {
		out = os.Stderr
	}
	return &Logger{
		out:    out,
		json:   strings.ToLower(strings.TrimSpace(format)) != "text",
		minLvl: parseLevel(level),
	}
}

func (l *Logger) Debug(msg string, kv ...any) { l.log(levelDebug, "debug", msg, kv...) }
func (l *Logger) Info(msg string, kv ...any)  { l.log(levelInfo, "info", msg, kv...) }
func (l *Logger) Warn(msg string, kv ...any)  { l.log(levelWarn, "warn", msg, kv...) }
func (l *Logger) Error(msg string, kv ...any) { l.log(levelError, "error", msg, kv...) }

func (l *Logger) log(lvl logLevel, lvlName, msg string, kv ...any) {
	if l == nil || lvl < l.minLvl {
		return
	}
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.json {
		rec := make(map[string]any, 3+len(kv)/2)
		rec["ts"] = ts
		rec["level"] = lvlName
		rec["msg"] = msg
		for i := 0; i+1 < len(kv); i += 2 {
			k := fmt.Sprintf("%v", kv[i])
			if errVal, ok := kv[i+1].(error); ok {
				rec[k] = errVal.Error()
			} else {
				rec[k] = kv[i+1]
			}
		}
		b, err := json.Marshal(rec)
		if err != nil {
			return
		}
		_, _ = l.out.Write(append(b, '\n'))
		return
	}

	var sb strings.Builder
	sb.WriteString(ts)
	sb.WriteByte(' ')
	sb.WriteString(strings.ToUpper(lvlName))
	sb.WriteByte(' ')
	sb.WriteString(msg)
	for i := 0; i+1 < len(kv); i += 2 {
		sb.WriteByte(' ')
		sb.WriteString(fmt.Sprintf("%v=%v", kv[i], kv[i+1]))
	}
	sb.WriteByte('\n')
	_, _ = io.WriteString(l.out, sb.String())
}
