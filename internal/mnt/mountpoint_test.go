package mnt

import "testing"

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
