//go:build !windows

package wsl

import (
	"context"
	"errors"
	"io"
	"os"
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

type Command struct {
	Stdin  *os.File
	Stdout *os.File
	Stderr *os.File
}

func Start(string, string) (*Command, error) {
	return nil, errors.New("WSL is only available on Windows")
}
func (c *Command) Kill() error { return errors.New("WSL is only available on Windows") }
func (c *Command) Wait() (uint32, error) {
	return 0, errors.New("WSL is only available on Windows")
}
func (c *Command) Close() error { return errors.New("WSL is only available on Windows") }
func Run(context.Context, string, string, io.Reader, io.Writer, io.Writer) (uint32, error) {
	return 0, errors.New("WSL is only available on Windows")
}
func UNCPath(context.Context, string, string) (string, error) {
	return "", errors.New("WSL is only available on Windows")
}
func IPv4Address(context.Context, string) (string, error) {
	return "", errors.New("WSL is only available on Windows")
}
func TargetAddress(_ context.Context, distro string) string { return distro }
