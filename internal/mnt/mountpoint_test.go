package mnt

import (
	"reflect"
	"testing"
)

func TestMountDirectoryPartsMirrorRemoteRoot(t *testing.T) {
	tests := []struct {
		name, root string
		windows    bool
		want       []string
	}{
		{name: "node", root: "/home/jay", want: []string{"node", "home", "jay"}},
		{name: "node", root: "/C:/ProgramData", windows: true, want: []string{"node", "c", "ProgramData"}},
		{name: "node", root: "/", want: []string{"node"}},
	}
	for _, test := range tests {
		t.Run(test.root, func(t *testing.T) {
			got, err := mountDirectoryParts(test.name, test.root, test.windows)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("parts = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestMountDirectoryPartsRejectUnsafeComponents(t *testing.T) {
	for _, test := range []struct{ name, root string }{
		{name: "", root: "/"},
		{name: "../node", root: "/"},
		{name: "node", root: "/home/../other"},
		{name: "node", root: "/home//other"},
	} {
		if _, err := mountDirectoryParts(test.name, test.root, false); err == nil {
			t.Errorf("mountDirectoryParts(%q, %q) succeeded", test.name, test.root)
		}
	}
}

func TestWindowsDriveRootMirrorsToLocalDirectory(t *testing.T) {
	if got := MirrorPath("/C:/Users/runner", true); got != "/c/Users/runner" {
		t.Fatalf("Windows drive mirror = %q, want /c/Users/runner", got)
	}
	if got := WirePath("/", "c/Users/runner", true); got != "/c:/Users/runner" {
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
			if got := RootContains(test.parent, test.child, test.windowsPaths); got != test.want {
				t.Errorf("RootContains(%q, %q, %t) = %t, want %t", test.parent, test.child, test.windowsPaths, got, test.want)
			}
		})
	}
}
