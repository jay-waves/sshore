package sshfront

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/wsl"
)

var ErrWSL = errors.New("WSL guest unavailable")

func RegisteredWSL(host string) bool {
	if host == "" {
		return false
	}
	ok, _ := wsl.IsRegistered(host)
	return ok
}

func Dial(ctx context.Context, opts sshio.Options, executable string, diagnostic io.Writer) (*sshio.Client, error) {
	if !RegisteredWSL(opts.Host) {
		return sshio.Dial(ctx, opts)
	}
	if len(opts.Args) != 0 {
		return nil, fmt.Errorf("WSL distributions do not accept SSH options")
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, err := sshio.DialWSL(startup, opts.Host, executable, diagnostic)
	if err != nil {
		return nil, fmt.Errorf("%w: WSL SSH: %w", ErrWSL, err)
	}
	return client, nil
}
