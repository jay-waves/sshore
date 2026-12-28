package ssh

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/jay-waves/sshore/internal/sshconfig"
	cryptossh "golang.org/x/crypto/ssh"
)

// privateFileSigner signs with a local key file and unlocks it on demand.
type privateFileSigner struct {
	key  cryptossh.PublicKey
	load func() (cryptossh.Signer, error)
}

func (s privateFileSigner) PublicKey() cryptossh.PublicKey { return s.key }

func (s privateFileSigner) Sign(random io.Reader, data []byte) (*cryptossh.Signature, error) {
	return s.SignWithAlgorithm(random, data, "")
}

func (s privateFileSigner) SignWithAlgorithm(random io.Reader, data []byte, algorithm string) (*cryptossh.Signature, error) {
	signer, err := s.load()
	if err != nil {
		return nil, err
	}
	if algorithm == "" || algorithm == signer.PublicKey().Type() {
		return signer.Sign(random, data)
	}
	if algorithmSigner, ok := signer.(cryptossh.AlgorithmSigner); ok {
		return algorithmSigner.SignWithAlgorithm(random, data, algorithm)
	}
	return nil, fmt.Errorf("IdentityFile key does not support %s", algorithm)
}

func readPrivateIdentity(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := sshconfig.CheckPrivateKeyFile(file); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

// NativeIdentity normalizes encrypted and PEM identities for wolfSSH.
func NativeIdentity(path string, unlock func() ([]byte, error)) ([]byte, error) {
	data, err := readPrivateIdentity(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	key, err := cryptossh.ParseRawPrivateKey(data)
	var locked *cryptossh.PassphraseMissingError
	if errors.As(err, &locked) {
		passphrase, promptErr := unlock()
		if promptErr != nil {
			return nil, promptErr
		}
		key, err = cryptossh.ParseRawPrivateKeyWithPassphrase(data, passphrase)
	}
	if err != nil {
		return nil, err
	}
	block, err := cryptossh.MarshalPrivateKey(key, "")
	if err != nil {
		return nil, err
	}
	return block.Bytes, nil
}

func privateIdentity(path string) (cryptossh.Signer, error) {
	data, err := readPrivateIdentity(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	return cryptossh.ParsePrivateKey(data)
}

func (c *connectionConfig) unlockIdentity(path string) (cryptossh.Signer, error) {
	data, err := readPrivateIdentity(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	for i := 0; i < c.passphraseAttempts; i++ {
		secret, err := c.passphrase("Passphrase for " + path)
		if err == nil {
			var signer cryptossh.Signer
			signer, err = cryptossh.ParsePrivateKeyWithPassphrase(data, secret)
			clear(secret)
			if !errors.Is(err, x509.IncorrectPasswordError) {
				return signer, err
			}
		} else {
			clear(secret)
			return nil, err
		}
	}
	return nil, fmt.Errorf("incorrect passphrase for IdentityFile %q", path)
}

func (c *connectionConfig) privateIdentities(ctx context.Context, paths []string) ([]cryptossh.Signer, error) {
	seen := make(map[string]bool)
	var signers []cryptossh.Signer
	var failures []error
	for _, path := range paths {
		var public cryptossh.PublicKey
		signer, err := privateIdentity(path)
		if err == nil {
			public = signer.PublicKey()
		} else {
			var encrypted *cryptossh.PassphraseMissingError
			if !errors.As(err, &encrypted) || c.passphrase == nil || c.passphraseAttempts <= 0 {
				c.debugf(ctx, "Identity file %q unavailable: %v", path, err)
				failures = append(failures, fmt.Errorf("IdentityFile %q: %w", path, err))
				continue
			}
			public = encrypted.PublicKey
			if public == nil {
				public = publicIdentity(path + ".pub")
			}
			if public == nil {
				signer, err = c.unlockIdentity(path)
				if err != nil {
					failures = append(failures, err)
					continue
				}
				public = signer.PublicKey()
			}
		}
		id := string(public.Marshal())
		if seen[id] {
			continue
		}
		seen[id] = true
		if c.debugEnabled() {
			c.debugf(ctx, "Identity file %q: %s", path, describePublicKey(public))
		}
		signers = append(signers, privateFileSigner{key: public, load: func() (cryptossh.Signer, error) {
			if signer == nil {
				loaded, err := c.unlockIdentity(path)
				if err != nil {
					return nil, err
				}
				if !bytes.Equal(public.Marshal(), loaded.PublicKey().Marshal()) {
					return nil, fmt.Errorf("IdentityFile %q does not match its public key", path)
				}
				signer = loaded
			}
			return signer, nil
		}})
	}
	return signers, errors.Join(failures...)
}

func publicIdentity(path string) cryptossh.PublicKey {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	defer clear(data)
	key, _, _, _, err := cryptossh.ParseAuthorizedKey(data)
	if err != nil {
		return nil
	}
	return key
}

func (c *connectionConfig) identityPaths() ([]string, error) {
	var paths []string
	var failures []error
	for _, name := range c.Values["identityfile"] {
		if name == "none" {
			continue
		}
		path, err := c.expand(name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		paths = append(paths, path)
	}
	return paths, errors.Join(failures...)
}

func (c *connectionConfig) identityCertificates(paths []string) []*cryptossh.Certificate {
	var certificates []*cryptossh.Certificate
	for _, path := range paths {
		if cert, ok := publicIdentity(path + "-cert.pub").(*cryptossh.Certificate); ok {
			certificates = append(certificates, cert)
		}
	}
	for _, name := range c.Values["certificatefile"] {
		if name != "none" {
			if path, err := c.expand(name); err == nil {
				if cert, ok := publicIdentity(path).(*cryptossh.Certificate); ok {
					certificates = append(certificates, cert)
				}
			}
		}
	}
	return certificates
}
