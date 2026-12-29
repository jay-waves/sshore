package ssh

import (
	"bytes"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
)

func TestEncryptedIdentity(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	password := []byte("fixture passphrase")
	encode := func() []byte {
		data, err := MarshalIdentity(key, password)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := encode()
	if bytes.Equal(data, encode()) {
		t.Fatal("reused encryption header")
	}
	decoded, err := parseIdentity(data, password)
	if err != nil || !key.Equal(decoded) {
		t.Fatalf("round trip failed: %v", err)
	}
	if _, err := parseIdentity(data, []byte("wrong")); !errors.Is(err, x509.IncorrectPasswordError) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != encryptedIdentity {
		t.Fatal("expected encrypted PEM")
	}
	for _, offset := range []int{0, 1, 1 + saltSize, headerSize, len(block.Bytes) - 1} {
		block.Bytes[offset] ^= 1
		if _, err := parseIdentity(pem.EncodeToMemory(block), password); err == nil {
			t.Errorf("accepted tampering at byte %d", offset)
		}
		block.Bytes[offset] ^= 1
	}
	block.Bytes = block.Bytes[:headerSize-1]
	if _, err := parseIdentity(pem.EncodeToMemory(block), password); err == nil {
		t.Fatal("accepted truncated header")
	}
}
