//go:build integration

package tests_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/jay-waves/sshore/internal/release"
	"github.com/rogpeppe/go-internal/testscript"
)

func TestLinuxInstaller(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	testscript.Run(t, testscript.Params{
		Dir: "testdata",
		Setup: func(env *testscript.Env) error {
			env.Setenv("REPO", repo)
			return nil
		},
	})
}

func TestWindowsReleaseFromLinux(t *testing.T) {
	const binary = "Windows release fixture"
	const name = "sshore_0.0.0_windows_amd64.zip"
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	entry, err := w.Create("sshore.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, binary); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{
		"v0.0.0/" + name:    {Data: archive.Bytes()},
		"v0.0.0/SHA256SUMS": {Data: fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(archive.Bytes()), name)},
	}
	server := httptest.NewServer(http.FileServerFS(files))
	defer server.Close()
	r, _, err := release.OpenBinary(t.Context(), server.URL, "0.0.0", "windows", release.AssetProgress{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := io.ReadAll(r); err != nil || string(got) != binary {
		t.Fatalf("Windows executable: %q, %v", got, err)
	}
}
