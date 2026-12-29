package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

func TestKeygenMLDSA65(t *testing.T) {
	for _, password := range []string{"", "test passphrase"} {
		path := filepath.Join(t.TempDir(), "id_mldsa65")
		public, err := createKeyPair(path, []byte(password))
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		if public.Type() != ssh.KeyAlgoMLDSA65 || !bytes.Equal(data, ssh.MarshalAuthorizedKey(public)) {
			t.Fatal("unexpected public key")
		}
		if _, err := sshio.PrivateIdentity(path); (err == nil) != (password == "") {
			t.Fatalf("unexpected key protection: %v", err)
		}
		prompted := false
		raw, err := sshio.NativeIdentity(path, func() ([]byte, error) { prompted = true; return []byte(password), nil })
		if err != nil {
			t.Fatal(err)
		}
		defer clear(raw)
		var identity struct {
			Public  []byte
			Private []byte `ssh:"rest"`
		}
		if err := ssh.Unmarshal(raw, &identity); err != nil {
			t.Fatal(err)
		}
		if prompted != (password != "") || !bytes.Equal(identity.Public, public.Marshal()) {
			t.Fatal("worker identity mismatch")
		}
	}
}
