package pty

import (
	"bytes"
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
	info, err := readInfo(strings.NewReader("\x00\x0b42\x00sh\x00/tmp\x00"))
	if err != nil || info.PID != 42 || info.Shell != "sh" || info.Directory != "/tmp" {
		t.Fatal(info, err)
	}
}
