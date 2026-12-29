//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshconfig"
	"golang.org/x/crypto/ssh"
)

func TestSSHPing(t *testing.T) {
	binary := integrationClient(t)
	server := newSSHD(t, &ssh.ServerConfig{NoClientAuth: true}, nil)
	go server.serveLogin()
	opts := server.options(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args := append([]string{"ping", opts.Host, "--count", "3"}, opts.Args...)
	out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "(3 samples)") {
		t.Fatalf("ping: %s (%v)", out, err)
	}
}

func TestSSHFileTrust(t *testing.T) {
	private, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	pk, err := sshio.MarshalIdentity(private, nil)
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
			if err := os.WriteFile(key, pk, 0600); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{config, key} {
				setSSHFileMode(t, path, tc.mode)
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
			sshd := newSSHD(t, &server, signer)
			go sshd.serveLogin()
			opts := sshd.options(t)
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

func TestSSHPublicKeyAuthentication(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	writeKey := func(name string, private *mldsa.PrivateKey, passphrase string) string {
		t.Helper()
		block, err := sshio.MarshalIdentity(private, []byte(passphrase))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, ".ssh", name)
		if err := os.WriteFile(path, block, 0600); err != nil {
			t.Fatal(err)
		}
		pub, err := ssh.NewPublicKey(private.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(pub), 0644); err != nil {
			t.Fatal(err)
		}
		setSSHFileMode(t, path, 0600)
		return path
	}
	firstKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(firstKey)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	secondPublic, err := ssh.NewPublicKey(secondKey.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	firstFile := writeKey("id_mldsa65", firstKey, "")
	locked := writeKey("locked", firstKey, "fixture")
	secondFile := writeKey("second", secondKey, "")
	for _, tc := range []struct {
		name      string
		args      []string
		accepted  ssh.PublicKey
		algorithm string
		ask       bool
	}{
		{"one selected file is offered before signing", []string{"-i", firstFile}, host.PublicKey(), ssh.KeyAlgoMLDSA65, false},
		{"a second identity signs with ML-DSA-65", []string{"-i", secondFile}, secondPublic, ssh.KeyAlgoMLDSA65, false},
		{"an encrypted key waits for acceptance before asking", []string{"-i", locked}, host.PublicKey(), ssh.KeyAlgoMLDSA65, true},
		{"a rejected encrypted identity stays locked while another key is tried", []string{"-i", locked, "-i", secondFile}, secondPublic, ssh.KeyAlgoMLDSA65, false},
		{"default key discovery probes even with one usable key", nil, host.PublicKey(), ssh.KeyAlgoMLDSA65, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Uint32
			var accepted atomic.Bool
			var atOffer uint32
			server := ssh.ServerConfig{
				PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
					if !bytes.Equal(key.Marshal(), tc.accepted.Marshal()) {
						return nil, fmt.Errorf("unrecognized key")
					}
					atOffer = writes.Load()
					accepted.Store(true)
					return nil, nil
				},
				VerifiedPublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey, p *ssh.Permissions, algorithm string) (*ssh.Permissions, error) {
					// Only an unsigned offer needs a server reply between accepting
					// the key and verifying its signature on this connection.
					if probe := writes.Load() != atOffer; !probe || algorithm != tc.algorithm {
						t.Errorf("key query=%t, signature=%s; want query=true, signature=%s", probe, algorithm, tc.algorithm)
					}
					return p, nil
				},
			}
			sshd := newSSHD(t, &server, host)
			sshd.writes = &writes
			go sshd.serveLogin()
			opts := sshd.options(t)
			opts.Environment = []string{"HOME=" + dir, "USERPROFILE=" + dir}
			opts.Args = append(opts.Args, "-o", "PreferredAuthentications=publickey", "-o", "PubkeyAcceptedAlgorithms=ssh-mldsa-65")
			opts.Args = append(opts.Args, tc.args...)
			var asked bool
			opts.Secret = func(context.Context, string) ([]byte, error) {
				asked = true
				if !tc.ask || !accepted.Load() {
					return nil, fmt.Errorf("unexpected passphrase prompt")
				}
				return []byte("fixture"), nil
			}
			client, err := sshio.Dial(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			client.Close()
			if asked != tc.ask {
				t.Errorf("passphrase prompt=%t, want %t", asked, tc.ask)
			}
		})
	}
}

func setSSHFileMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		me, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		args := []string{path, "/inheritance:r", "/grant:r", "*" + me.Uid + ":(F)"}
		if mode == 0644 {
			args = append(args, "*S-1-1-0:(R)")
		} else if mode == 0666 {
			args = append(args, "*S-1-1-0:(M)")
		}
		if out, err := exec.Command("icacls", args...).CombinedOutput(); err != nil {
			t.Fatalf("set fixture ACL: %v: %s", err, out)
		}
	} else if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
