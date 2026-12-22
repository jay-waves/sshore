package ssh

import (
	"crypto/rand"
	"crypto/rsa"
	"strconv"
	"strings"
	"testing"

	cryptossh "golang.org/x/crypto/ssh"
)

func TestMinimumRSASizeDefaultsTo3072(t *testing.T) {
	cfg, err := resolvedConfig(t)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := cfg.minimumRSASize(); err != nil || n != 3072 {
		t.Fatalf("default RequiredRSASize = %d, %v", n, err)
	}
	for _, bits := range []int{1024, 2048, 3072} {
		cfg, err = resolvedConfig(t, "-o", "RequiredRSASize="+strconv.Itoa(bits))
		if err != nil {
			t.Fatal(err)
		}
		if n, err := cfg.minimumRSASize(); err != nil || n != bits {
			t.Fatalf("RequiredRSASize %d = %d, %v", bits, n, err)
		}
	}
	if _, err := resolvedConfig(t, "-o", "RequiredRSASize=1023"); err == nil {
		t.Fatal("accepted RequiredRSASize below 1024")
	}
}

func TestShortRSAKeyFailsTheDefaultFloor(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	public, err := cryptossh.NewPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRSAKeySize(public, 3072); err == nil {
		t.Fatal("1024-bit RSA key passed the default floor")
	}
	if err := checkRSAKeySize(public, 1024); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityAgentAndPKCS11ProviderStopTheConnection(t *testing.T) {
	for _, tc := range []struct{ option, key string }{
		{"IdentityAgent=SSH_AUTH_SOCK", "identityagent"},
		{"IdentityAgent=/run/user/1000/openssh_agent.sock", "identityagent"},
		{"PKCS11Provider=/usr/lib/opensc-pkcs11.so", "pkcs11provider"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			_, err := resolvedConfig(t, "-o", tc.option)
			if err == nil || !strings.Contains(err.Error(), tc.key+" is not supported") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestDisabledIdentityAgentAndPKCS11ProviderAreAllowed(t *testing.T) {
	for _, option := range []string{"IdentityAgent=none", "PKCS11Provider=none", "AddKeysToAgent=yes"} {
		if _, err := resolvedConfig(t, "-o", option); err != nil {
			t.Fatalf("%s: %v", option, err)
		}
	}
}

func TestSourceAddressAndQuietOptions(t *testing.T) {
	cfg, err := resolvedConfig(t, "-b", "127.0.0.2", "-q")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.get("bindaddress"); got != "127.0.0.2" {
		t.Fatalf("BindAddress = %q", got)
	}
	if got := cfg.get("loglevel"); got != "QUIET" {
		t.Fatalf("LogLevel = %q", got)
	}
}

func resolvedConfig(t *testing.T, args ...string) (*connectionConfig, error) {
	t.Helper()
	dir := t.TempDir()
	return resolveConfig(t.Context(), Options{
		Host:        "box",
		Directory:   dir,
		Environment: []string{"HOME=" + dir, "USERPROFILE=" + dir},
		Args:        append([]string{"-F", "none"}, args...),
	})
}
