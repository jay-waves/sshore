package ssh

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"

	"github.com/jay-waves/sshore/internal/workerargs"
)

type nativeWorkerArgs struct {
	Host          string   `arg:"--ssh-host,required"`
	Port          string   `arg:"--ssh-port,required"`
	User          string   `arg:"--user,required"`
	Auth          string   `arg:"--auth,required"`
	SecretStdin   bool     `arg:"--secret-stdin"`
	HostKeySHA256 []string `arg:"--host-key-sha256"`
}

// NativeWorkerHandoff contains the SSH arguments and stdin secret used by
// native workers. Call Clear when the worker has consumed the secret.
type NativeWorkerHandoff struct {
	Args   []string
	Secret []byte
}

func (h *NativeWorkerHandoff) Clear() {
	clear(h.Secret)
	h.Secret = nil
}

// PrepareNativeWorkerHandoff builds the common SSH authentication interface
// used by the native mount and tunnel workers.
func PrepareNativeWorkerHandoff(ctx context.Context, destination Destination,
	prompt func(context.Context, string) ([]byte, error)) (NativeWorkerHandoff, error) {
	keys, err := destination.NativeHostKeys()
	if err != nil {
		return NativeWorkerHandoff{}, err
	}
	identities := make([]string, 0, len(destination.IdentityFiles))
	for _, path := range destination.IdentityFiles {
		info, statErr := os.Stat(path)
		if statErr == nil && info.Mode().IsRegular() {
			identities = append(identities, path)
		}
	}
	auth := "password"
	var secret []byte
	if len(identities) != 0 {
		auth = "publickey"
		var passphrase []byte
		defer func() { clear(passphrase) }()
		var keyErr, promptErr error
		for _, path := range identities {
			key, err := NativeIdentity(path, func() ([]byte, error) {
				if passphrase == nil {
					passphrase, promptErr = prompt(ctx, path)
				}
				return passphrase, promptErr
			})
			if promptErr != nil {
				clear(secret)
				return NativeWorkerHandoff{}, promptErr
			}
			if err != nil {
				keyErr = err
				continue
			}
			if len(secret) != 0 {
				secret = append(secret, ' ')
			}
			secret = base64.StdEncoding.AppendEncode(secret, key)
			clear(key)
		}
		if len(secret) == 0 {
			return NativeWorkerHandoff{}, keyErr
		}
	} else {
		secret, err = prompt(ctx, "\x00password:"+destination.User+"@"+destination.Host)
	}
	if err != nil {
		clear(secret)
		return NativeWorkerHandoff{}, err
	}

	var hostKeySHA256 []string
	for _, key := range keys {
		hostKeySHA256 = append(hostKeySHA256, fmt.Sprintf("%x", sha256.Sum256(key.Marshal())))
	}
	args, err := workerargs.Encode(nativeWorkerArgs{
		Host: destination.Host, Port: destination.Port, User: destination.User, Auth: auth,
		SecretStdin: true, HostKeySHA256: hostKeySHA256,
	})
	if err != nil {
		clear(secret)
		return NativeWorkerHandoff{}, err
	}
	return NativeWorkerHandoff{Args: args, Secret: secret}, nil
}
