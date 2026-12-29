package ssh

import (
	"strings"
	"testing"
)

func TestSuiteRejectsOtherAlgorithms(t *testing.T) {
	for _, opt := range []string{"Ciphers=aes128-ctr", "KexAlgorithms=curve25519-sha256", "HostKeyAlgorithms=ssh-ed25519", "PubkeyAcceptedAlgorithms=rsa-sha2-512"} {
		if _, err := resolvedConfig(t, "-o", opt); err == nil {
			t.Errorf("accepted %s", opt)
		}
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
