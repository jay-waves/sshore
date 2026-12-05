package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jay-waves/sshore/internal/release"
	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/pkg/sftp/v2"
)

const ClientDirectory = ".sshore/clients"
const ResetMarker = ".reset"

var ErrMissing = errors.New("remote deployment is absent")

func openDeploymentFiles(ctx context.Context, client *sshio.Client) (_ *sftp.Client, _ func(), result error) {
	session, err := client.NewSession()
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if result != nil {
			_ = session.Close()
		}
	}()
	in, err := session.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := session.RequestSubsystem("sftp"); err != nil {
		return nil, nil, fmt.Errorf("open SFTP for remote deployment: %w", err)
	}
	ftp, err := sftp.NewClientPipe(ctx, out, in)
	if err != nil {
		return nil, nil, err
	}
	return ftp, func() {
		_ = ftp.Close()
		_ = session.Close()
	}, nil
}

func Prepare(ctx context.Context, client *sshio.Client, id, version, releaseBase string, install bool,
	progress release.AssetProgress, track func(int64, io.Reader, func(io.Reader) error) error,
	beforeUpload func([]string) error) (home string, uploaded bool, err error) {
	ftp, closeFiles, err := openDeploymentFiles(ctx, client)
	if err != nil {
		return "", false, err
	}
	defer closeFiles()
	home, err = ftp.RealPath(".")
	if err != nil {
		return "", false, err
	}
	pathPlatform, err := remotePathPlatform(home)
	if err != nil {
		return "", false, err
	}
	relative := binaryPath(pathPlatform, id, version)
	destination := path.Join(home, relative)
	exists, err := deploymentExists(ftp, destination)
	if err != nil {
		return "", false, err
	}
	if !exists && !install {
		return "", false, ErrMissing
	}
	platform := pathPlatform
	if platform == "unix" {
		platform, err = probeUnixPlatform(ctx, client)
		if err != nil {
			return "", false, err
		}
	}
	if err := checkDeployment(ctx, client, platform, home, relative, !exists); err != nil {
		return "", false, err
	}
	if !exists {
		versions, err := listVersions(ctx, ftp, home, pathPlatform, id)
		if err != nil {
			return "", false, err
		}
		if err := beforeUpload(versions); err != nil {
			return "", false, err
		}
		marker := path.Join(path.Dir(destination), ResetMarker)
		if err := ftp.RemoveFile(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", false, err
		}
		source, size, err := release.OpenBinary(ctx, releaseBase, version, platform, progress)
		if err != nil {
			return "", false, err
		}
		defer source.Close()
		if err := track(size, source, func(reader io.Reader) error {
			return uploadDeployment(ftp, reader, destination, platform == "windows")
		}); err != nil {
			return "", false, err
		}
		if err := checkDeployment(ctx, client, platform, home, relative, false); err != nil {
			return "", false, err
		}
		return home, true, nil
	}
	return home, false, nil
}

// The SFTP home determines path syntax but does not distinguish Unix hosts.
func remotePathPlatform(home string) (string, error) {
	drive := strings.TrimPrefix(home, "/")
	if len(drive) >= 3 && drive[1:3] == ":/" {
		return "windows", nil
	}
	if !strings.HasPrefix(home, "/") {
		return "", fmt.Errorf("unsupported SSH home path %q", home)
	}
	return "unix", nil
}

func probeUnixPlatform(ctx context.Context, client *sshio.Client) (string, error) {
	process, err := client.Start("uname -sm", io.Discard)
	if err != nil {
		return "", fmt.Errorf("detect remote platform: %w", err)
	}
	defer process.Close()
	stop := context.AfterFunc(ctx, func() { process.Close() })
	defer stop()
	_ = process.CloseWrite()
	const limit = 128
	data, err := io.ReadAll(io.LimitReader(process, limit))
	if err != nil {
		return "", fmt.Errorf("detect remote platform: %w", err)
	}
	if len(data) == limit {
		return "", fmt.Errorf("unexpected output detecting remote platform")
	}
	if err := process.Wait(); err != nil {
		return "", fmt.Errorf("detect remote platform: %w", err)
	}
	switch platform := strings.Join(strings.Fields(string(data)), " "); platform {
	case "Linux x86_64":
		return "linux", nil
	case "Darwin arm64":
		return "darwin", nil
	default:
		return "", fmt.Errorf("unsupported SSH platform %q", platform)
	}
}

func binaryPath(platform, id, version string) string {
	return path.Join(ClientDirectory, id, version, release.BinaryName(platform))
}

func Command(home, id, version, command string) (string, error) {
	p, err := remotePathPlatform(home)
	if err != nil {
		return "", err
	}
	binary := binaryPath(p, id, version)
	if p == "windows" {
		binary = `.\` + strings.ReplaceAll(binary, "/", `\`)
	} else {
		binary = shell.QuotePOSIX(path.Join(home, binary))
	}
	return binary + " " + command, nil
}

func deploymentExists(ftp *sftp.Client, name string) (bool, error) {
	info, err := ftp.LStat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("deployment target is not a regular file: %s", name)
	}
	return true, nil
}

func uploadDeployment(ftp *sftp.Client, source io.Reader, destination string, windows bool) error {
	var nonce [32]byte
	rand.Read(nonce[:])
	temporary := destination + "." + hex.EncodeToString(nonce[:]) + ".tmp"
	f, err := ftp.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	defer ftp.Remove(temporary)
	_, copyErr := io.Copy(f, source)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	if !windows {
		if err := ftp.Chmod(temporary, 0700); err != nil {
			return err
		}
	}
	if err := ftp.Rename(temporary, destination); err != nil {
		if exists, checkErr := deploymentExists(ftp, destination); checkErr != nil || !exists {
			return err
		}
	}
	return nil
}

// Versions lists executable deployments belonging to this client on the SSH account.
func Versions(ctx context.Context, client *sshio.Client, id string) ([]string, error) {
	ftp, closeFiles, err := openDeploymentFiles(ctx, client)
	if err != nil {
		return nil, err
	}
	defer closeFiles()
	home, err := ftp.RealPath(".")
	if err != nil {
		return nil, err
	}
	platform, err := remotePathPlatform(home)
	if err != nil {
		return nil, err
	}
	return listVersions(ctx, ftp, home, platform, id)
}

func listVersions(ctx context.Context, ftp *sftp.Client, home, platform, id string) ([]string, error) {
	entries, err := ftp.ReadDirContext(ctx, path.Join(home, ClientDirectory, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var versions []string
	for _, entry := range entries {
		version := entry.Name()
		if !entry.IsDir() || !release.Valid(version) {
			continue
		}
		_, err := ftp.LStat(path.Join(home, binaryPath(platform, id, version)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	slices.Sort(versions)
	return versions, nil
}

func Remove(ctx context.Context, client *sshio.Client, id, version string) error {
	ftp, closeFiles, err := openDeploymentFiles(ctx, client)
	if err != nil {
		return err
	}
	defer closeFiles()
	home, err := ftp.RealPath(".")
	if err != nil {
		return err
	}
	platform, err := remotePathPlatform(home)
	if err != nil {
		return err
	}
	target := path.Join(home, binaryPath(platform, id, version))
	if err := ftp.RemoveFile(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove remote server: %w", err)
	}
	return nil
}
