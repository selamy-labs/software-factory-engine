package main

import (
	"bytes"
	"context"
	"fmt"
	"github.com/selamy-labs/software-factory-engine/internal/telemetry"
	"io"
	"regexp"
	"sync"
)

// Redacted replaces every key-shaped token in the log.
const Redacted = "[redacted]"

// keyPattern is internal/intake/redact.go's pattern, verbatim: an
// OpenRouter key (`sk-or-` and 16+ key characters) or any 32-plus run of
// base64 or hex characters. A signed URL's signature and a child key both
// match; a 40-hex commit SHA does too, which is the price of never
// logging a key.
var keyPattern = regexp.MustCompile(`sk-or-[A-Za-z0-9_-]{16,}|[A-Za-z0-9+/=_-]{32,}`)

// Redact replaces every key-shaped token in s.
func Redact(s string) string {
	return keyPattern.ReplaceAllLiteralString(s, Redacted)
}

// logger keeps the redacted launcher.log in memory for upload and mirrors
// it to stderr. Every line is redacted before it is stored or written.
type logger struct {
	mu  sync.Mutex
	buf bytes.Buffer
	w   io.Writer
}

func newLogger(w io.Writer) *logger {
	if w == nil {
		w = io.Discard
	}
	return &logger{w: w}
}

// Printf formats, redacts and records one line.
func (l *logger) Printf(format string, args ...any) {
	line := Redact(fmt.Sprintf(format, args...)) + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.WriteString(line)
	_, _ = io.WriteString(l.w, "launcher: "+line)
}

// Bytes is the log so far.
func (l *logger) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Clone(l.buf.Bytes())
}

// Correlation records only SDK-generated trace/span IDs. It never accepts a
// string from a request, agent, or application log; ordinary logs stay redacted.
func (l *logger) Correlation(ctx context.Context) {
	attrs := telemetry.LogAttrs(ctx)
	if len(attrs) == 0 {
		return
	}
	var line bytes.Buffer
	line.WriteString("telemetry")
	for _, attr := range attrs {
		fmt.Fprintf(&line, " %s=%s", attr.Key, attr.Value.String())
	}
	line.WriteByte('\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(line.Bytes())
	_, _ = io.WriteString(l.w, "launcher: "+line.String())
}
