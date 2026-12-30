package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSSHOptions(t *testing.T) {
	for _, flag := range []string{"-cfoo", "-mbar", "-C", "-oCiphers=test", "-oMACs=test", "-oCompression=yes", "-L1234"} {
		if _, err := cliCommands["shell"].parse([]string{flag, "host"}, "shell"); err == nil {
			t.Errorf("accepted %s", flag)
		}
	}
	if _, err := cliCommands["shell"].parse([]string{"-p22", "-i", "key", "host"}, "shell"); err != nil {
		t.Fatal(err)
	}
}

func TestListStacks(t *testing.T) {
	var out bytes.Buffer
	writeListWidth(&out, inventory{Shells: []Shell{
		{Instance: 0x11, Stack: 0x31, Position: 1, State: taskActive},
		{Instance: 0x31, Stack: 0x31, State: taskWaiting},
		{Instance: 0x21, Stack: 0x21, State: taskActive},
	}}, 0, false, 120)
	body := out.String()
	if !strings.Contains(body, "╰─▶ 00000011") || strings.Index(body, "00000031") > strings.Index(body, "00000011") {
		t.Fatal(body)
	}
}
