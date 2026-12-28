package ssh

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/jay-waves/sshore/internal/workerargs"
)

type nativeWorkerArgs struct {
	Host              string   `arg:"--ssh-host,NOT NULL"`
	Port              string   `arg:"--ssh-port,NOT NULL"`
	User              string   `arg:"--user,NOT NULL"`
	Auth              string   `arg:"--auth,NOT NULL"`
	SecretStdin       bool     `arg:"--secret-stdin"`
	HostKeySHA256     []string `arg:"--host-key-sha256,REPEAT"`
	HostKeyAlgorithms string   `arg:"--host-key-algorithms,NOT NULL"`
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
		passphrase, err := prompt(ctx, identities[0])
		if err != nil {
			return NativeWorkerHandoff{}, err
		}
		defer clear(passphrase)
		var keyErr error
		for _, path := range identities {
			key, err := NativeIdentity(path, passphrase)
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

	var algorithms []string
	var hostKeySHA256 []string
	for _, key := range keys {
		algo := key.Type()
		switch algo {
		case "ssh-rsa":
			algo = "rsa-sha2-512,rsa-sha2-256"
		case "ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521":
		default:
			continue
		}
		if !slices.Contains(algorithms, algo) {
			algorithms = append(algorithms, algo)
		}
		hostKeySHA256 = append(hostKeySHA256, fmt.Sprintf("%x", sha256.Sum256(key.Marshal())))
	}
	if len(algorithms) == 0 {
		clear(secret)
		return NativeWorkerHandoff{}, fmt.Errorf("no supported SSH host key for %s", destination.Host)
	}
	args, err := workerargs.Encode(nativeWorkerArgs{
		Host: destination.Host, Port: destination.Port, User: destination.User, Auth: auth,
		SecretStdin: true, HostKeySHA256: hostKeySHA256,
		HostKeyAlgorithms: strings.Join(algorithms, ","),
	})
	if err != nil {
		clear(secret)
		return NativeWorkerHandoff{}, err
	}
	return NativeWorkerHandoff{Args: args, Secret: secret}, nil
}
