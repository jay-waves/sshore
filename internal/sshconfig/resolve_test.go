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

func TestCheckAlgorithm(t *testing.T) {
	for spec, allowed := range map[string]bool{"": true, "ssh-mldsa-*": true, "+other": true, "^other": true, "other,ssh-mldsa-65": true, "-other": true, "-ssh-*": false, "other": false, "+": false, "other,,ssh-mldsa-65": false} {
		if err := CheckAlgorithm("ssh-mldsa-65", spec); (err == nil) != allowed {
			t.Errorf("%q: %v", spec, err)
		}
	}
}
