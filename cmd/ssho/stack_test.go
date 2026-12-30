package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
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

func TestListHostSummary(t *testing.T) {
	info := HostInfo{Hostname: "node", OS: "Linux", Arch: "amd64", Uptime: "3d 12:00"}
	if got := inventoryHostSummary("dev", info); got != "node · Linux amd64 · up 3d 12:00" {
		t.Fatal(got)
	}
	info = HostInfo{Hostname: "dev", Arch: "arm64"}
	if got := inventoryHostSummary("dev", info); got != "arm64" {
		t.Fatal(got)
	}
}

func TestListStacks(t *testing.T) {
	inv := inventory{Shells: []Shell{
		{Instance: 0x11, Stack: 0x31, Position: 2, State: taskActive},
		{Instance: 0x31, Stack: 0x31, State: taskWaiting},
		{Instance: 0x21, Stack: 0x21, State: taskActive},
		{Instance: 0x41, Stack: 0x31, Position: 1, State: taskWaiting},
		{Instance: 0x51, Stack: 0x51, State: taskWaiting},
		{Instance: 0x61, Stack: 0x51, Position: 1, State: taskActive},
	}}
	for _, width := range []int{0, 40, 80} {
		var out bytes.Buffer
		writeListWidth(&out, inv, 0x11, true, width)
		body := ansi.Strip(out.String())
		t.Logf("width %d\n%s", width, body)
		for _, want := range []string{"   00000021", "╭○ 00000031", "├○ 00000041", "╰● 00000011", "╭○ 00000051", "╰○ 00000061"} {
			_, rest, ok := strings.Cut(body, want)
			if !ok || strings.HasPrefix(rest, "*") {
				t.Fatalf("expected %q in %q", want, body)
			}
			body = rest
		}
	}
}

func TestListStandaloneShell(t *testing.T) {
	inv := inventory{Shells: []Shell{{Instance: 0x21, State: taskActive}}}
	var out bytes.Buffer
	writeListWidth(&out, inv, 0x21, false, 80)
	if !strings.Contains(out.String(), "│  ● 00000021 ") {
		t.Fatal(out.String())
	}
	out.Reset()
	writeListWidth(&out, inv, 0, false, 80)
	if !strings.Contains(out.String(), "│ 00000021 ") {
		t.Fatal(out.String())
	}
}
