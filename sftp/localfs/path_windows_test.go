package localfs

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"testing"
)

func TestWindowsSFTPPaths(t *testing.T) {
	for _, fixture := range []struct{ input, native, wire string }{
		{`D:\team\src`, `D:\team\src`, "/D:/team/src"},
		{"/D:", `D:\`, "/D:"},
		{`\\nas\share`, `\\nas\share`, "/unc/nas/share"},
		{"//nas/share/team", `\\nas\share\team`, "/unc/nas/share/team"},
		{`\\?\UNC\nas\share\team`, `\\nas\share\team`, "/unc/nas/share/team"},
		{`\\wsl$\Ubuntu\home`, `\\wsl$\Ubuntu\home`, "/unc/wsl$/Ubuntu/home"},
		{"/wsl.localhost/Ubuntu/home", `\\wsl.localhost\Ubuntu\home`, "/unc/wsl.localhost/Ubuntu/home"},
	} {
		t.Run(fixture.input, func(t *testing.T) {
			native, err := DecodePath(fixture.input)
			if err != nil || native != fixture.native {
				t.Fatalf("native path = %q, %v; want %q", native, err, fixture.native)
			}
			wire, err := EncodePath(native)
			if err != nil || wire != fixture.wire {
				t.Fatalf("SFTP path = %q, %v; want %q", wire, err, fixture.wire)
			}
			// The client cleans and joins paths using POSIX rules on every host.
			child, err := DecodePath(path.Join(wire, "file.txt"))
			if want := filepath.Join(fixture.native, "file.txt"); err != nil || child != want {
				t.Fatalf("SFTP child = %q, %v; want %q", child, err, want)
			}
		})
	}

	handler := ServerHandler{WorkDir: "/D:/team"}
	for input, want := range map[string]string{
		"src": `D:\team\src`, "/Users/name": `D:\Users\name`, "/": `D:\`,
		"/C:/Users/name": `C:\Users\name`, "/unc/nas/share": `\\nas\share`,
	} {
		if got, err := handler.LocalPath(input); err != nil || got != want {
			t.Errorf("LocalPath(%q) = %q, %v; want %q", input, got, err, want)
		}
	}

	for _, invalid := range []string{`D:relative`, `\\nas`, `/unc/nas/`, `/unc/nas/..`, `\\.\pipe\name`, `\\?\GLOBALROOT\Device`} {
		if _, err := DecodePath(invalid); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("DecodePath(%q) error = %v, want invalid path", invalid, err)
		}
	}
}
