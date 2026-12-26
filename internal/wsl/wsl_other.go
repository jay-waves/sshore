//go:build !windows

package wsl

import (
	"context"
	"errors"
	"io"
	"net"
)

var errWSLUnavailable = errors.New("WSL is only available on Windows")

func Distributions() ([]string, error) { return nil, errWSLUnavailable }

func IsRegistered(string) (bool, error) { return false, errWSLUnavailable }

func uncPath(context.Context, string, string) (string, error) {
	return "", errWSLUnavailable
}

func Dial(context.Context, string, string, io.Writer) (net.Conn, error) {
	return nil, errWSLUnavailable
}
