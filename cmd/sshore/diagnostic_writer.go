package main

import (
	"strings"
	"sync"

	"github.com/rs/zerolog"
)

// diagnosticWriter turns diagnostic output into individually identifiable log lines.
type diagnosticWriter struct {
	mu      sync.Mutex
	log     *zerolog.Logger
	pending string
}

func newDiagnosticWriter(log *zerolog.Logger) *diagnosticWriter {
	return &diagnosticWriter{log: log}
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
		s.log.Warn().Msg(cleanText(line))
		s.pending = rest
	}
	return len(p), nil
}

func (s *diagnosticWriter) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		s.log.Warn().Msg(cleanText(s.pending))
		s.pending = ""
	}
}
