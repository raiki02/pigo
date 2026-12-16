// Package eventlog writes one JSON object per line to a private local log
// file for diagnostics. It never replaces the session audit log and never
// feeds back into model context or terminal output.
package eventlog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	DefaultMaxBytes = 8 << 20
	MaxErrorBytes   = 4 << 10
	MaxFieldBytes   = 16 << 10
)

// Logger appends JSONL events to one file. Methods are safe for concurrent
// use and a nil logger is a no-op.
type Logger struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	size     int64
	maxBytes int64
	secrets  []string
	now      func() time.Time // tests may override; nil means time.Now
}

// Open creates the log directory (0700) and opens path in append mode (0600).
// Existing paths must be regular files. secrets are replaced with "[redacted]"
// in every logged string value.
func Open(path string, maxBytes int64, secrets ...string) (*Logger, error) {
	if path == "" {
		return nil, errors.New("log path is empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("log path is not a regular file")
	}
	l := &Logger{file: f, path: path, size: st.Size(), maxBytes: maxBytes}
	for _, s := range secrets {
		if s = strings.TrimSpace(s); s != "" {
			l.secrets = append(l.secrets, s)
		}
	}
	return l, nil
}

func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Log writes one JSON line with time, level and event plus the caller fields.
// A nil, closed or failed logger is a no-op. Reserved field names are prefixed.
func (l *Logger) Log(level, event string, fields map[string]any) {
	if l == nil {
		return
	}
	now := time.Now
	if l.now != nil {
		now = l.now
	}
	obj := make(map[string]any, len(fields)+3)
	for k, v := range fields {
		switch k {
		case "time", "level", "event":
			k = "x_" + k
		}
		obj[k] = l.clean(v)
	}
	obj["time"] = now().Format(time.RFC3339Nano)
	obj["level"] = level
	obj["event"] = event
	line, err := json.Marshal(obj)
	if err != nil {
		return
	}
	l.write(append(line, '\n'))
}

func (l *Logger) clean(v any) any {
	switch x := v.(type) {
	case string:
		return l.redact(Truncate(x, MaxFieldBytes))
	case error:
		return l.redact(Truncate(x.Error(), MaxFieldBytes))
	case []string:
		out := make([]string, len(x))
		for i, s := range x {
			out[i] = l.redact(Truncate(s, MaxFieldBytes))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = l.clean(val)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, m := range x {
			out[i] = l.clean(m).(map[string]any)
		}
		return out
	default:
		return x // int/int64/float64/bool primitives only
	}
}

func (l *Logger) redact(s string) string {
	for _, secret := range l.secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	return s
}

func (l *Logger) write(line []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return
	}
	if l.size > 0 && l.size+int64(len(line)) > l.maxBytes {
		l.rotateLocked()
	}
	if l.file == nil {
		return
	}
	n, err := l.file.Write(line)
	if err != nil {
		l.file.Close()
		l.file = nil
		return
	}
	l.size += int64(n)
}

func (l *Logger) rotateLocked() {
	_ = l.file.Close()
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		// Keep appending to the original file rather than losing events.
		l.file, _ = os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		return
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		l.file = nil
		return
	}
	l.file, l.size = f, 0
}

// Truncate cuts s to at most max bytes on a UTF-8 boundary and appends a
// marker when anything was removed.
func Truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…[truncated]"
}
