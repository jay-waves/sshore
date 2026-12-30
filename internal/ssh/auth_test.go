package ssh

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	cryptossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestCopyAuthSecretsClearsSourceAfterCopy(t *testing.T) {
	first := []byte("alpha")
	second := []byte("beta")
	got, err := copyAuthSecrets([][]byte{first, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Fatal("auth strings mismatch")
	}
	// The string must keep the secret after the source buffer is zeroed.
	// A shared backing array would wipe the value the SSH library still needs.
	requireCleared(t, first)
	requireCleared(t, second)

	password := []byte("alpha")
	text, err := copyAuthSecret(password, nil)
	if err != nil || text != "alpha" {
		t.Fatal("password string mismatch")
	}
	requireCleared(t, password)

	for _, secret := range [][]byte{nil, {}} {
		text, err = copyAuthSecret(secret, nil)
		if err != nil || text != "" {
			t.Fatal("empty password mismatch")
		}
	}
}

func TestCopyAuthSecretsErrorClearsSourceWithoutStrings(t *testing.T) {
	first := []byte("alpha")
	second := []byte("beta")
	stop := errors.New("stopped")
	got, err := copyAuthSecrets([][]byte{first, nil, second}, stop)
	if !errors.Is(err, stop) || got != nil {
		t.Fatal("failed prompt returned auth strings")
	}
	requireCleared(t, first)
	requireCleared(t, second)

	password := []byte("alpha")
	text, err := copyAuthSecret(password, stop)
	if !errors.Is(err, stop) || text != "" {
		t.Fatal("failed password prompt returned a string")
	}
	requireCleared(t, password)
}

func TestPasswordAuthClearsSecretAfterHandshake(t *testing.T) {
	secret := []byte("alpha")
	config, accepted := passwordServer(secret)
	err := authHandshake(t, "password", config, func(_ context.Context, prompt string) ([]byte, error) {
		if bytes.Contains([]byte(prompt), []byte("alpha")) {
			t.Fatal("password prompt included the secret")
		}
		return secret, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !accepted.Load() {
		t.Fatal("server did not accept the password")
	}
	requireCleared(t, secret)
}

func TestKeyboardInteractiveAuthClearsSecretsAfterHandshake(t *testing.T) {
	secrets := [][]byte{[]byte("alpha"), []byte("beta")}
	config, accepted := keyboardServer(secrets)
	var prompts int
	err := authHandshake(t, "keyboard-interactive", config, func(_ context.Context, prompt string) ([]byte, error) {
		if bytes.Contains([]byte(prompt), []byte("alpha")) || bytes.Contains([]byte(prompt), []byte("beta")) {
			t.Fatal("challenge prompt included a secret")
		}
		if prompts >= len(secrets) {
			return nil, errors.New("unexpected extra challenge prompt")
		}
		secret := secrets[prompts]
		prompts++
		return secret, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if prompts != len(secrets) {
		t.Fatalf("challenge prompts = %d, want %d", prompts, len(secrets))
	}
	if !accepted.Load() {
		t.Fatal("server did not accept the challenge answers")
	}
	for _, secret := range secrets {
		requireCleared(t, secret)
	}
}

func TestPasswordPromptErrorClearsSecret(t *testing.T) {
	secret := []byte("alpha")
	config, accepted := passwordServer(secret)
	stop := errors.New("stopped")
	err := authHandshake(t, "password", config, func(context.Context, string) ([]byte, error) {
		return secret, stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("dial error = %v, want stopped", err)
	}
	if accepted.Load() {
		t.Fatal("server accepted a canceled password prompt")
	}
	requireCleared(t, secret)
}

func TestKeyboardInteractivePromptErrorClearsSecrets(t *testing.T) {
	secrets := [][]byte{[]byte("alpha"), []byte("beta")}
	config, accepted := keyboardServer(secrets)
	stop := errors.New("stopped")
	var prompts int
	err := authHandshake(t, "keyboard-interactive", config, func(context.Context, string) ([]byte, error) {
		secret := secrets[prompts]
		prompts++
		if prompts == 1 {
			return secret, nil
		}
		return secret, stop
	})
	if !errors.Is(err, stop) {
		t.Fatalf("dial error = %v, want stopped", err)
	}
	if prompts != len(secrets) {
		t.Fatalf("challenge prompts = %d, want %d", prompts, len(secrets))
	}
	if accepted.Load() {
		t.Fatal("server accepted a canceled challenge")
	}
	for _, secret := range secrets {
		requireCleared(t, secret)
	}
}

func requireCleared(t *testing.T, secret []byte) {
	t.Helper()
	for _, b := range secret {
		if b != 0 {
			t.Fatal("secret buffer was not cleared")
		}
	}
}

func passwordServer(want []byte) (*cryptossh.ServerConfig, *atomic.Bool) {
	accepted := &atomic.Bool{}
	expected := append([]byte(nil), want...)
	return &cryptossh.ServerConfig{
		PasswordCallback: func(_ cryptossh.ConnMetadata, password []byte) (*cryptossh.Permissions, error) {
			if !bytes.Equal(password, expected) {
				return nil, errors.New("rejected")
			}
			accepted.Store(true)
			return nil, nil
		},
	}, accepted
}

func keyboardServer(want [][]byte) (*cryptossh.ServerConfig, *atomic.Bool) {
	accepted := &atomic.Bool{}
	expected := make([]string, len(want))
	for i, secret := range want {
		expected[i] = string(secret)
	}
	return &cryptossh.ServerConfig{
		KeyboardInteractiveCallback: func(_ cryptossh.ConnMetadata, client cryptossh.KeyboardInteractiveChallenge) (*cryptossh.Permissions, error) {
			questions := []string{"first", "second"}
			echoes := []bool{false, true}
			answers, err := client("title", "instruction", questions[:len(expected)], echoes[:len(expected)])
			if err != nil {
				return nil, err
			}
			if len(answers) != len(expected) {
				return nil, errors.New("rejected")
			}
			for i := range expected {
				if answers[i] != expected[i] {
					return nil, errors.New("rejected")
				}
			}
			accepted.Store(true)
			return nil, nil
		},
	}, accepted
}

func authHandshake(t *testing.T, method string, config *cryptossh.ServerConfig, secret func(context.Context, string) ([]byte, error)) error {
	t.Helper()
	private, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := cryptossh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		conn, _, _, err := cryptossh.NewServerConn(raw, config)
		if err == nil {
			conn.Close()
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	known := filepath.Join(dir, "known_hosts")
	entry := append([]byte("[127.0.0.1]:"+port+" "), cryptossh.MarshalAuthorizedKey(signer.PublicKey())...)
	if err := os.WriteFile(known, entry, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := Dial(ctx, Options{
		Host: "test@127.0.0.1", Directory: dir,
		Environment: []string{"HOME=" + dir, "USERPROFILE=" + dir},
		Args: []string{
			"-F", "none", "-p", port,
			"-o", "ConnectTimeout=5",
			"-o", "StrictHostKeyChecking=yes",
			"-o", "UserKnownHostsFile=" + known,
			"-o", "GlobalKnownHostsFile=none",
			"-o", "PreferredAuthentications=" + method,
			"-o", "PubkeyAuthentication=no",
		},
		Secret: secret,
	})
	if err != nil {
		return err
	}
	client.Close()
	return nil
}

func nativeTestHost(t *testing.T) (Destination, string, cryptossh.PublicKey) {
	t.Helper()
	private, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	key, err := cryptossh.NewPublicKey(private.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "known_hosts")
	dest := Destination{Host: "localhost", Port: "2222", HostKeyAlias: "alias", KnownHosts: []string{file}}
	line := knownhosts.HashHostname("alias") + " " + string(cryptossh.MarshalAuthorizedKey(key))
	return dest, line, key
}

func TestNativeWorkerStdin(t *testing.T) {
	dest, line, _ := nativeTestHost(t)
	dest.User = "test"
	if err := os.WriteFile(dest.KnownHosts[0], []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"", true}, {"two words", true}, {"a\rb", false}, {"a\nb", false}, {"a\x00b", false},
	} {
		secret := []byte(tc.value)
		h, err := PrepareNativeWorkerHandoff(t.Context(), dest, func(context.Context, string) ([]byte, error) { return secret, nil })
		if (err == nil) != tc.valid {
			t.Fatalf("credential %q: %v", tc.value, err)
		}
		if tc.valid {
			b, err := io.ReadAll(h.Stdin())
			if err != nil || string(b) != tc.value+"\n" {
				t.Fatalf("credential line %q: %v", b, err)
			}
			h.Clear()
		}
		if !bytes.Equal(secret, make([]byte, len(secret))) {
			t.Fatal("credential not cleared")
		}
	}
}

func TestNativeHostKeys(t *testing.T) {
	dest, line, key := nativeTestHost(t)
	file := dest.KnownHosts[0]
	for _, test := range []struct {
		data    string
		trusted bool
	}{
		{line, true}, {"@cert-authority " + line, false}, {line + "@revoked " + line, false},
	} {
		if err := os.WriteFile(file, []byte(test.data), 0600); err != nil {
			t.Fatal(err)
		}
		keys, err := dest.NativeHostKeys()
		if test.trusted != (err == nil) || test.trusted && (len(keys) != 1 || !bytes.Equal(keys[0].Marshal(), key.Marshal())) {
			t.Fatalf("trusted=%t got %d keys, %v", test.trusted, len(keys), err)
		}
	}
}

func TestWSLKeyExchange(t *testing.T) {
	sender, receiver := net.Pipe()
	defer sender.Close()
	defer receiver.Close()
	deadline := time.Now().Add(5 * time.Second)
	sender.SetDeadline(deadline)
	receiver.SetDeadline(deadline)
	sent := make(chan error, 1)
	go func() {
		_, err := sendWSLKey(sender)
		sent <- err
	}()
	key, err := readWSLKey(receiver)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if key.Type() != cryptossh.KeyAlgoMLDSA65 {
		t.Fatalf("unexpected WSL key %s", key.Type())
	}
}
