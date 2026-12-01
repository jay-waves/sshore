//go:build integration

package tests_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/fips140"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshconfig"
	"golang.org/x/crypto/ssh"
)

func TestSSHHostCertificateTrust(t *testing.T) {
	authority, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ssh.NewSignerFromKey(authority)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, signature, policy string
		accept                  bool
	}{
		{"an RSA authority vouches for an Ed25519 host", ssh.KeyAlgoRSASHA256, "", true},
		{"the CA signature follows its own configured policy", ssh.KeyAlgoRSASHA256, "CASignatureAlgorithms=rsa-sha2-512", false},
		{"the minimum RSA size also applies to the authority", ssh.KeyAlgoRSASHA256, "RequiredRSASize=3072", false},
		{"the default CA policy rejects obsolete signatures", ssh.KeyAlgoRSA, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.signature == ssh.KeyAlgoRSA && fips140.Enabled() {
				t.Skip("FIPS mode cannot create the obsolete test signature")
			}
			sign, err := ssh.NewSignerWithAlgorithms(ca.(ssh.AlgorithmSigner), []string{tc.signature})
			if err != nil {
				t.Fatal(err)
			}
			cert := &ssh.Certificate{Key: host.PublicKey(), CertType: ssh.HostCert, ValidPrincipals: []string{"127.0.0.1"}, ValidBefore: ssh.CertTimeInfinity}
			if err := cert.SignCert(rand.Reader, sign); err != nil {
				t.Fatal(err)
			}
			certified, err := ssh.NewCertSigner(cert, host)
			if err != nil {
				t.Fatal(err)
			}
			opts := trustFixture(t, &ssh.ServerConfig{NoClientAuth: true}, certified, "@cert-authority ", ca.PublicKey())
			if tc.policy != "" {
				opts.Args = append(opts.Args, "-o", tc.policy)
			}
			client, err := sshio.Dial(t.Context(), opts)
			if client != nil {
				client.Close()
			}
			if (err == nil) != tc.accept {
				t.Fatalf("host certificate accepted=%t, want %t (handshake: %v)", err == nil, tc.accept, err)
			}
		})
	}
}

func TestSSHFileTrust(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.MarshalPrivateKey(private, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                string
		mode                os.FileMode
		configOK, privateOK bool
	}{
		{"only the owner can read or write", 0600, true, true},
		{"other users can read", 0644, true, false},
		{"other users can write", 0666, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config, key := filepath.Join(dir, "config"), filepath.Join(dir, "id")
			if err := os.WriteFile(config, []byte("Host fixture\n  User alice\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(key, pem.EncodeToMemory(pk), 0600); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{config, key} {
				if runtime.GOOS == "windows" {
					me, err := user.Current()
					if err != nil {
						t.Fatal(err)
					}
					args := []string{path, "/inheritance:r", "/grant:r", "*" + me.Uid + ":(F)"}
					if tc.mode == 0644 {
						args = append(args, "*S-1-1-0:(R)")
					} else if tc.mode == 0666 {
						args = append(args, "*S-1-1-0:(M)")
					}
					if out, err := exec.Command("icacls", args...).CombinedOutput(); err != nil {
						t.Fatalf("set fixture ACL: %v: %s", err, out)
					}
				} else if err := os.Chmod(path, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			r, err := sshconfig.Resolve(t.Context(), sshconfig.Request{Host: "fixture", Sources: []sshconfig.Source{{Path: config, Base: dir, CheckMode: true}}})
			if (err == nil) != tc.configOK || err == nil && !slices.Equal(r.Values["user"], []string{"alice"}) {
				t.Fatalf("config allowed=%t, want %t (resolve: %v)", err == nil, tc.configOK, err)
			}
			server := ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
				if !bytes.Equal(signer.PublicKey().Marshal(), offered.Marshal()) {
					return nil, fmt.Errorf("unexpected identity")
				}
				return nil, nil
			}}
			opts := trustFixture(t, &server, signer, "", signer.PublicKey())
			opts.Args = append(opts.Args, "-i", key, "-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none")
			client, err := sshio.Dial(t.Context(), opts)
			if client != nil {
				client.Close()
			}
			if (err == nil) != tc.privateOK {
				t.Fatalf("private key allowed=%t, want %t (handshake: %v)", err == nil, tc.privateOK, err)
			}
		})
	}
}

func trustFixture(t *testing.T, config *ssh.ServerConfig, host ssh.Signer, marker string, trusted ssh.PublicKey) sshio.Options {
	t.Helper()
	config.AddHostKey(host)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		raw, err := listener.Accept()
		if err == nil {
			defer raw.Close()
			if conn, _, _, err := ssh.NewServerConn(raw, config); err == nil {
				conn.Close()
			}
		}
	}()
	dir := t.TempDir()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	known := filepath.Join(dir, "known_hosts")
	entry := append([]byte(marker+"[127.0.0.1]:"+port+" "), ssh.MarshalAuthorizedKey(trusted)...)
	if err := os.WriteFile(known, entry, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-F", "none", "-p", port, "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + known, "-o", "GlobalKnownHostsFile=none"}
	return sshio.Options{Host: "test@127.0.0.1", Args: args, Directory: dir, Environment: os.Environ()}
}
