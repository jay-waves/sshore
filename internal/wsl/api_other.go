//go:build !windows

package wsl

import (
	"context"
	"errors"
	"io"
	"net"
)

var errUnavailable = errors.New("WSL is only available on Windows")

func Distributions() ([]string, error) { return nil, errUnavailable }

func IsRegistered(string) (bool, error) { return false, errUnavailable }

func uncPath(context.Context, string, string) (string, error) {
	return "", errUnavailable
}

func Dial(context.Context, string, string, io.Writer) (net.Conn, error) {
	return nil, errUnavailable
}
