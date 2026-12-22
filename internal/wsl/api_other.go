//go:build !windows

package wsl

import (
	"context"
	"errors"
	"io"
	"net"
)

func Distributions() ([]string, error) { return nil, errors.New("WSL is only available on Windows") }

func IsRegistered(string) (bool, error) { return false, errors.New("WSL is only available on Windows") }

func Run(context.Context, string, string, io.Reader, io.Writer, io.Writer) (uint32, error) {
	return 0, errors.New("WSL is only available on Windows")
}
func UNCPath(context.Context, string, string) (string, error) {
	return "", errors.New("WSL is only available on Windows")
}
func TargetAddress(_ context.Context, distro string) string { return distro }

func Dial(context.Context, string, string, io.Writer) (net.Conn, error) {
	return nil, errors.New("WSL is only available on Windows")
}
