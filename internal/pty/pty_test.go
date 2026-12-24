package pty

import (
	"strings"
	"testing"
)

func TestManagedReadiness(t *testing.T) {
	info, err := readInfo(strings.NewReader("\x00\x0b42\x00sh\x00/tmp\x00"))
	if err != nil || info.PID != 42 || info.Shell != "sh" || info.Directory != "/tmp" {
		t.Fatal(info, err)
	}
}
