package main

import (
	"fmt"
	"strings"
	"sync"

	"log/slog"
)

// diagnosticWriter turns diagnostic output into individually identifiable log lines.
type diagnosticWriter struct {
	mu      sync.Mutex
	log     *slog.Logger
	pending string
	kind    string
}

func newDiagnosticWriter(log *slog.Logger, kind string) *diagnosticWriter {
	return &diagnosticWriter{log: log, kind: kind}
}

func (s *diagnosticWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending += string(p)
	for {
		line, rest, ok := strings.Cut(s.pending, "\n")
		if !ok {
			break
		}
		s.log.Warn(fmt.Sprintf("%s: %s", s.kind, cleanText(line)))
		s.pending = rest
	}
	return len(p), nil
}

func (s *diagnosticWriter) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		s.log.Warn(fmt.Sprintf("%s: %s", s.kind, cleanText(s.pending)))
		s.pending = ""
	}
}
