//go:build integration

package tests_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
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
	verifyReleaseDownload(t, "windows", name, binary, archive.Bytes())
}

func TestMacOSReleaseFromLinux(t *testing.T) {
	const binary = "macOS arm64 release fixture"
	const name = "sshore_0.0.0_darwin_arm64.tar.gz"
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	w := tar.NewWriter(gz)
	if err := w.WriteHeader(&tar.Header{Name: "sshore", Mode: 0755, Size: int64(len(binary))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, binary); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	verifyReleaseDownload(t, "darwin", name, binary, archive.Bytes())
}

func verifyReleaseDownload(t *testing.T, target, name, binary string, archive []byte) {
	t.Helper()
	files := fstest.MapFS{
		"v0.0.0/" + name:    {Data: archive},
		"v0.0.0/SHA256SUMS": {Data: fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(archive), name)},
	}
	server := httptest.NewServer(http.FileServerFS(files))
	defer server.Close()
	r, size, err := release.OpenBinary(t.Context(), server.URL, "0.0.0", target, release.AssetProgress{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := io.ReadAll(r); err != nil || string(got) != binary || size != int64(len(binary)) {
		t.Fatalf("%s executable: %q (%d bytes), %v", target, got, size, err)
	}
}
