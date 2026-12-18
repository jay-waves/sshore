package main

import (
	"runtime"
	"testing"
)

func TestWindowsDriveRootMirrorsToLocalDirectory(t *testing.T) {
	if got := mountMirrorPath("/C:/Users/runner", true); got != "/c/Users/runner" {
		t.Fatalf("Windows drive mirror = %q, want /c/Users/runner", got)
	}
	if got := mountWirePath("/", "c/Users/runner", true); got != "/c:/Users/runner" {
		t.Fatalf("Windows drive wire path = %q, want /c:/Users/runner", got)
	}
}

func TestRemoteRootContainsUsesPathBoundaries(t *testing.T) {
	tests := []struct {
		parent, child string
		windowsPaths  bool
		want          bool
	}{
		{parent: "/", child: "/home/user", want: true},
		{parent: "/srv", child: "/srv/app", want: true},
		{parent: "/srv/app", child: "/srv/app", want: true},
		{parent: "/srv/app", child: "/srv/application", want: false},
		{parent: "/srv/A", child: "/srv/a/file", want: false},
		{parent: "/C:/", child: "/c:/Users", windowsPaths: true, want: true},
	}
	for _, test := range tests {
		t.Run(test.parent+"_"+test.child, func(t *testing.T) {
			if got := mountRootContains(test.parent, test.child, test.windowsPaths); got != test.want {
				t.Errorf("mountRootContains(%q, %q, %t) = %t, want %t", test.parent, test.child, test.windowsPaths, got, test.want)
			}
		})
	}
}

func TestValidateNameWindowsDevices(t *testing.T) {
	for _, name := range []string{"CONIN$", "conout$", "NUL .txt", "LPT1 .log"} {
		if validateMountName(name) == nil {
			t.Errorf("accepted device name %q", name)
		}
	}
	for _, name := range []string{"console.txt", "report 1.txt", "LPT10.log"} {
		if err := validateMountName(name); err != nil {
			t.Errorf("rejected ordinary filename %q: %v", name, err)
		}
	}
}

func TestMountManagementNamesFollowFilesystemCase(t *testing.T) {
	for _, test := range []struct {
		name string
		want bool
	}{
		{name: "n", want: true},
		{name: ".ssho", want: true},
		{name: "N", want: runtime.GOOS == "windows"},
		{name: "mnt", want: false},
		{name: ".SSHO", want: runtime.GOOS == "windows"},
		{name: "other", want: false},
	} {
		if got := isMountManagementName(test.name); got != test.want {
			t.Errorf("isMountManagementName(%q) = %t, want %t", test.name, got, test.want)
		}
	}
}
