package release

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
)

const maxAssetSize = 64 << 20

// TagPrefix selects the release channel used for cross-platform deployment.
// Stable releases use v, while the plan9 branch uses o.
var TagPrefix = "v"

var assetClient = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || req.URL.Scheme != via[0].URL.Scheme {
		return fmt.Errorf("invalid release download redirect")
	}
	return nil
}}

// AssetProgress reports the HTTP request and tracks bytes read from a successful response.
type AssetProgress struct {
	Start    func(name string)
	Transfer func(name string, size int64, source io.Reader, read func(io.Reader) error) error
}

func BinaryName(target string) string {
	if target == "windows" {
		return "ssho.exe"
	}
	return "ssho"
}

// TargetArch returns the release architecture for the target OS.
func TargetArch(target string) string {
	switch target {
	case "linux", "windows":
		return "amd64"
	case "darwin":
		return "arm64"
	default:
		return ""
	}
}

// ArchiveName names the packaged release asset for a supported target OS.
func ArchiveName(version, target string) string {
	return ArchiveNameForTag(version, "v", target)
}

func ArchiveNameForTag(version, prefix, target string) string {
	extension := ".tar.gz"
	if target == "windows" {
		extension = ".zip"
	}
	name := "ssho_"
	if prefix != "v" {
		name += prefix
	}
	return name + version + "_" + target + "_" + TargetArch(target) + extension
}

// OpenBinary returns the deployment binary and its uncompressed size in bytes.
func OpenBinary(ctx context.Context, baseURL, version, target string, progress AssetProgress) (io.ReadCloser, int64, error) {
	arch := TargetArch(target)
	if arch == "" {
		return nil, 0, fmt.Errorf("unsupported release platform %q", target)
	}
	if runtime.GOOS == target && runtime.GOARCH == arch {
		exe, err := os.Executable()
		if err != nil {
			return nil, 0, err
		}
		file, err := os.Open(exe)
		if err != nil {
			return nil, 0, err
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return nil, 0, err
		}
		return file, info.Size(), nil
	}
	if !Valid(version) {
		return nil, 0, fmt.Errorf("cross-platform remote deployment requires a published release")
	}
	data, err := downloadBinary(ctx, baseURL, version, target, progress)
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func downloadBinary(ctx context.Context, baseURL, version, target string, progress AssetProgress) ([]byte, error) {
	binary := BinaryName(target)
	name := ArchiveNameForTag(version, TagPrefix, target)
	base := baseURL + "/" + TagPrefix + version + "/"
	manifest, err := readAsset(ctx, base, "SHA256SUMS", 16<<10, progress)
	if err != nil {
		return nil, err
	}
	var expected string
	for line := range strings.SplitSeq(string(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == name {
			if expected != "" {
				return nil, fmt.Errorf("duplicate release checksum for %s", name)
			}
			expected = fields[0]
		}
	}
	if len(expected) != 2*sha256.Size {
		return nil, fmt.Errorf("release checksum missing for %s", name)
	}
	archive, err := readAsset(ctx, base, name, maxAssetSize, progress)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(archive)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), expected) {
		return nil, fmt.Errorf("release checksum mismatch for %s", name)
	}
	if target == "windows" {
		z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range z.File {
			if f.Name == binary && f.Mode().IsRegular() {
				r, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer r.Close()
				return readBounded(r, maxAssetSize)
			}
		}
	} else {
		gz, err := gzip.NewReader(bytes.NewReader(archive))
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			entry, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			if entry.Name == binary && entry.Typeflag == tar.TypeReg {
				return readBounded(tr, maxAssetSize)
			}
		}
	}
	return nil, fmt.Errorf("release archive %s lacks %s", name, binary)
}

func readAsset(ctx context.Context, base, name string, limit int64, progress AssetProgress) ([]byte, error) {
	url := base + name
	request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	if progress.Start != nil {
		progress.Start(name)
	}
	response, err := assetClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, response.Status)
	}
	if progress.Transfer == nil {
		return readBounded(response.Body, limit)
	}
	var data []byte
	err = progress.Transfer(name, response.ContentLength, response.Body, func(source io.Reader) error {
		var err error
		data, err = readBounded(source, limit)
		return err
	})
	return data, err
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("release asset exceeds %d bytes", limit)
	}
	return data, err
}
