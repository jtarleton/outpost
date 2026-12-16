package ops

import (
	"bytes"
	"strings"
	"sync"
)

// lineWriter turns command output into one event per line, redacting known
// secret values on the way. Lines are capped so a progress bar without
// newlines can't build an unbounded buffer.
type lineWriter struct {
	mu      sync.Mutex
	buf     []byte
	emit    func(string)
	secrets []string
}

const maxLogLine = 4096

func newLineWriter(emit func(string), secrets []string) *lineWriter {
	return &lineWriter{emit: emit, secrets: secrets}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexAny(w.buf, "\r\n")
		if i < 0 {
			break
		}
		w.send(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > maxLogLine {
		w.send(string(w.buf))
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

// Flush emits any partial final line.
func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.send(string(w.buf))
		w.buf = w.buf[:0]
	}
}

// Line emits one line directly.
func (w *lineWriter) Line(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.send(s)
}

func (w *lineWriter) send(s string) {
	s = strings.TrimRight(s, " \t")
	if strings.TrimSpace(s) == "" {
		return
	}
	for _, sec := range w.secrets {
		s = strings.ReplaceAll(s, sec, "[redacted]")
	}
	if len(s) > maxLogLine {
		s = s[:maxLogLine] + "…"
	}
	w.emit(s)
}
