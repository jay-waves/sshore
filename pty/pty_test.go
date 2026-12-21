package pty

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWorkerResults(t *testing.T) {
	for _, tc := range []struct {
		end     string
		code    int
		problem string
	}{
		{"C\x00\x03255", 255, ""},
		{"C\x00\x010", 0, ""},
		{"M\x00\x00", 255, "missing SSH exit status"},
		{"S\x00\x04TERM", 255, "TERM"},
		{"X\x00\x00", 0, ""},
		{"D\x00\x02x", -1, "unexpected EOF"},
		{"R\x00\x00", -1, "invalid PTY output frame"},
	} {
		var output bytes.Buffer
		input := "R\x00\x00D\x00\x03\x00\xffx" + tc.end
		code, err := new(worker).receive(iotest.OneByteReader(strings.NewReader(input)), &output)
		if code != tc.code || output.String() != "\x00\xffx" || (err == nil) != (tc.problem == "") || err != nil && !strings.Contains(err.Error(), tc.problem) {
			t.Errorf("end %q: got %d, %v, output %q", tc.end, code, err, output.String())
		}
	}
}

func TestManagedReadiness(t *testing.T) {
	const start = "R\x00\x00"
	w := &worker{ready: make(chan ProcessInfo, 1)}
	if _, err := w.receive(strings.NewReader(start+"D\x00\x01x"), io.Discard); err == nil {
		t.Fatal("accepted data before process information")
	}
	const info = "42\x00sh\x00/tmp\x00"
	code, err := w.receive(strings.NewReader(start+"I\x00\x0b"+info+"C\x00\x017"), io.Discard)
	if err != nil || code != 7 {
		t.Fatalf("result %d, %v", code, err)
	}
	if got := <-w.ready; got.PID != 42 || got.Shell != "sh" || got.Directory != "/tmp" {
		t.Fatalf("process %+v", got)
	}
}
