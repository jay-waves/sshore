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

func uncPath(context.Context, string, string) (string, error) {
	return "", errors.New("WSL is only available on Windows")
}
func Dial(context.Context, string, string, io.Writer) (net.Conn, error) {
	return nil, errors.New("WSL is only available on Windows")
}
