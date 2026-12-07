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
