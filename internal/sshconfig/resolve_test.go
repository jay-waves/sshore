package sshconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseWindowsPathLists(t *testing.T) {
	opt, err := ParseOption(`UserKnownHostsFile="C:\Users\Example Person\known_hosts" "D:\ssh\known_hosts#2" # note`)
	want := []string{`C:\Users\Example Person\known_hosts`, `D:\ssh\known_hosts#2`}
	if err != nil || !reflect.DeepEqual(opt.Values, want) {
		t.Fatalf("paths %q, %v", opt.Values, err)
	}
}

func TestAgentAndPKCS11OptionsRemainParsed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	text := "Host example\n  IdentityAgent SSH_AUTH_SOCK\n  PKCS11Provider /usr/lib/opensc-pkcs11.so\n"
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(t.Context(), Request{
		Host:    "example",
		Sources: []Source{{Path: path, Base: dir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Values["identityagent"]) != 1 || got.Values["identityagent"][0] != "SSH_AUTH_SOCK" {
		t.Fatalf("IdentityAgent = %q", got.Values["identityagent"])
	}
	if len(got.Values["pkcs11provider"]) != 1 || got.Values["pkcs11provider"][0] != "/usr/lib/opensc-pkcs11.so" {
		t.Fatalf("PKCS11Provider = %q", got.Values["pkcs11provider"])
	}
}

func TestAlgorithms(t *testing.T) {
	supported := []string{"ssh-ed25519", "ssh-ed25519-cert", "rsa-sha2-256", "rsa-sha2-512"}
	for _, tc := range []struct {
		spec string
		want []string
	}{
		{"^rsa-sha2-512", []string{"rsa-sha2-512", "ssh-ed25519", "ssh-ed25519-cert", "rsa-sha2-256"}},
		{"-ssh-ed25519*", []string{"rsa-sha2-256", "rsa-sha2-512"}},
		{"+ssh-ed25519", supported}, {"+unsupported", supported}, {"^unsupported", supported},
		{"rsa-sha2-512,rsa-sha2-512,unsupported,ssh-ed25519", []string{"rsa-sha2-512", "ssh-ed25519"}},
		{"-*", []string{}}, {"ssh-rsa", []string{}},
	} {
		got, err := Algorithms(supported, tc.spec)
		if !reflect.DeepEqual(tc.want, got) || err != nil {
			t.Errorf("%s: got %v, %v; want %v", tc.spec, got, err, tc.want)
		}
	}
	for _, invalid := range []string{"+", "ssh-ed25519,,rsa-sha2-512"} {
		if _, err := Algorithms(supported, invalid); err == nil {
			t.Errorf("accepted invalid algorithm list %q", invalid)
		}
	}
}
