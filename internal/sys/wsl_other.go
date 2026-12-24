//go:build !windows

package sys

import (
	"context"
	"errors"
	"io"
	"net"
)

var errWSLUnavailable = errors.New("WSL is only available on Windows")

func WSLDistributions() ([]string, error) { return nil, errWSLUnavailable }

func IsWSLRegistered(string) (bool, error) { return false, errWSLUnavailable }

func wslUNCPath(context.Context, string, string) (string, error) {
	return "", errWSLUnavailable
}

func DialWSL(context.Context, string, string, io.Writer) (net.Conn, error) {
	return nil, errWSLUnavailable
}
