package sftp

import (
	"runtime"
	"testing"
)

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
		if got := IsMountManagementName(test.name); got != test.want {
			t.Errorf("IsMountManagementName(%q) = %t, want %t", test.name, got, test.want)
		}
	}
}
