package ssh

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"

	"filippo.io/age"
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

// MarshalIdentity stores PKCS#8 in PEM, optionally encrypted with age scrypt.
func MarshalIdentity(key *mldsa.PrivateKey, password []byte) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	defer clear(der)
	block := pem.Block{Type: "PRIVATE KEY", Bytes: der}
	if len(password) > 0 {
		r, err := age.NewScryptRecipient(string(password))
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		w, err := age.Encrypt(&buf, r)
		if err != nil {
			return nil, err
		}
		if _, err = w.Write(der); err != nil {
			return nil, err
		}
		if err = w.Close(); err != nil {
			return nil, err
		}
		block = pem.Block{Type: "AGE ENCRYPTED PRIVATE KEY", Bytes: buf.Bytes()}
	}
	return pem.EncodeToMemory(&block), nil
}

func parseIdentity(data, password []byte) (*mldsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("expected PEM private key")
	}
	defer clear(block.Bytes)
	der := block.Bytes
	switch block.Type {
	case "PRIVATE KEY":
	case "AGE ENCRYPTED PRIVATE KEY":
		if password == nil {
			return nil, &cryptossh.PassphraseMissingError{}
		}
		id, err := age.NewScryptIdentity(string(password))
		if err != nil {
			return nil, err
		}
		r, err := age.Decrypt(bytes.NewReader(der), id)
		if err != nil {
			return nil, x509.IncorrectPasswordError
		}
		der, err = io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		defer clear(der)
	default:
		return nil, errors.New("expected ML-DSA-65 PKCS#8 private key")
	}
	raw, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	key, ok := raw.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != mldsa.MLDSA65() {
		return nil, errors.New("expected ML-DSA-65 private key")
	}
	return key, nil
}

func identitySigner(data, password []byte) (cryptossh.Signer, error) {
	key, err := parseIdentity(data, password)
	if err != nil {
		return nil, err
	}
	return cryptossh.NewSignerFromKey(key)
}

// NativeIdentity frames the SSH public key and PKCS#8 DER for wolfSSH.
func NativeIdentity(path string, unlock func() ([]byte, error)) ([]byte, error) {
	data, err := readPrivateIdentity(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	key, err := parseIdentity(data, nil)
	var locked *cryptossh.PassphraseMissingError
	if errors.As(err, &locked) {
		passphrase, promptErr := unlock()
		if promptErr != nil {
			return nil, promptErr
		}
		key, err = parseIdentity(data, passphrase)
	}
	if err != nil {
		return nil, err
	}
	pub, err := cryptossh.NewPublicKey(key.PublicKey())
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	defer clear(der)
	return cryptossh.Marshal(&struct {
		Public  []byte
		Private []byte `ssh:"rest"`
	}{pub.Marshal(), der}), nil
}

// PrivateIdentity loads an unencrypted ML-DSA-65 identity.
func PrivateIdentity(path string) (cryptossh.Signer, error) {
	data, err := readPrivateIdentity(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	return identitySigner(data, nil)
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
			signer, err = identitySigner(data, secret)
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
		signer, err := PrivateIdentity(path)
		if err == nil {
			public = signer.PublicKey()
		} else {
			var encrypted *cryptossh.PassphraseMissingError
			if !errors.As(err, &encrypted) || c.passphrase == nil || c.passphraseAttempts <= 0 {
				c.debugf(ctx, "Identity file %q unavailable: %v", path, err)
				failures = append(failures, fmt.Errorf("IdentityFile %q: %w", path, err))
				continue
			}
			public = publicIdentity(path + ".pub")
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
