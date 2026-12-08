package ipc

import (
	json "encoding/json/v2"
	"io"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
)

const (
	MaxControlMessage = 64*1024 + 4096
)

type ControlStream interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func WriteJSON(w io.Writer, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return ssh.WriteControlFrame(w, body, MaxControlMessage)
}

func ReadJSON(r io.Reader, target any, options ...json.Options) error {
	body, err := ssh.ReadControlFrame(r, MaxControlMessage)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target, options...)
}

func WriteStream(stream ControlStream, value any) error {
	_ = stream.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := WriteJSON(stream, value)
	_ = stream.SetWriteDeadline(time.Time{})
	return err
}

func ValidVersion(version string) bool {
	_, ok := versionParts(version)
	return ok
}

// CompatibleVersions lets a newer peer accept an older version only when the
// newer version explicitly declares backward compatibility.
func CompatibleVersions(local, peer string, backwardCompatible bool) bool {
	if local == peer && ValidVersion(local) {
		return true
	}
	order, ok := compareVersions(local, peer)
	return ok && (order < 0 || backwardCompatible)
}

func compareVersions(a, b string) (int, bool) {
	aa, ok := versionParts(a)
	if !ok {
		return 0, false
	}
	bb, ok := versionParts(b)
	if !ok {
		return 0, false
	}
	for i := range aa {
		if len(aa[i]) < len(bb[i]) {
			return -1, true
		}
		if len(aa[i]) > len(bb[i]) {
			return 1, true
		}
		if order := strings.Compare(aa[i], bb[i]); order != 0 {
			return order, true
		}
	}
	return 0, true
}

func versionParts(version string) ([3]string, bool) {
	major, rest, ok := strings.Cut(version, ".")
	if !ok {
		return [3]string{}, false
	}
	minor, patch, ok := strings.Cut(rest, ".")
	if !ok {
		return [3]string{}, false
	}
	parts := [3]string{major, minor, patch}
	for _, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return [3]string{}, false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return [3]string{}, false
			}
		}
	}
	return parts, true
}
