//go:build !windows

package wsl

import (
	"context"
	"errors"
	"io"
)

type Configuration struct {
	Version                     uint32
	DefaultUID                  uint32
	Flags                       uint32
	DefaultEnvironmentVariables []string
}

func GetConfiguration(string) (Configuration, error) {
	return Configuration{}, errors.New("WSL is only available on Windows")
}
func Distributions() ([]string, error) { return nil, errors.New("WSL is only available on Windows") }

func IsRegistered(string) (bool, error) { return false, errors.New("WSL is only available on Windows") }
func LaunchInteractive(string, string, bool) (uint32, error) {
	return 0, errors.New("WSL is only available on Windows")
}
func Run(context.Context, string, string, io.Reader, io.Writer, io.Writer) (uint32, error) {
	return 0, errors.New("WSL is only available on Windows")
}
func UNCPath(context.Context, string, string) (string, error) {
	return "", errors.New("WSL is only available on Windows")
}
func IPv4Address(context.Context, string) (string, error) {
	return "", errors.New("WSL is only available on Windows")
}
