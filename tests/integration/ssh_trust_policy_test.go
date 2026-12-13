//go:build integration

package tests_test

import (
	"bytes"
	"context"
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
	"sync/atomic"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshconfig"
	"golang.org/x/crypto/ssh"
)

func TestSSHHostCertificateTrust(t *testing.T) {
	authorities := make(map[int]ssh.Signer, 2)
	for _, bits := range []int{2048, 3072} {
		key, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		authorities[bits] = signer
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
		bits                    int
		accept                  bool
	}{
		{"an RSA authority vouches for an Ed25519 host", ssh.KeyAlgoRSASHA256, "", 3072, true},
		{"the CA signature follows its own configured policy", ssh.KeyAlgoRSASHA256, "CASignatureAlgorithms=rsa-sha2-512", 3072, false},
		{"the default RSA floor rejects a shorter authority", ssh.KeyAlgoRSASHA256, "", 2048, false},
		{"an explicit RequiredRSASize keeps a shorter authority", ssh.KeyAlgoRSASHA256, "RequiredRSASize=2048", 2048, true},
		{"the minimum RSA size also applies to the authority", ssh.KeyAlgoRSASHA256, "RequiredRSASize=4096", 3072, false},
		{"the default CA policy rejects obsolete signatures", ssh.KeyAlgoRSA, "", 3072, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.signature == ssh.KeyAlgoRSA && fips140.Enabled() {
				t.Skip("FIPS mode cannot create the obsolete test signature")
			}
			ca := authorities[tc.bits]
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
			opts := trustFixture(t, &ssh.ServerConfig{NoClientAuth: true}, certified, "@cert-authority ", ca.PublicKey(), nil)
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
			opts := trustFixture(t, &server, signer, "", signer.PublicKey(), nil)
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
	writeKey := func(name string, private any, passphrase string) string {
		t.Helper()
		var block *pem.Block
		var err error
		if passphrase == "" {
			block, err = ssh.MarshalPrivateKey(private, "")
		} else {
			block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
		}
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, ".ssh", name)
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
		setSSHFileMode(t, path, 0600)
		return path
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(edKey)
	if err != nil {
		t.Fatal(err)
	}
	// 3072 matches the unset RequiredRSASize floor.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	rsaPublic, err := ssh.NewPublicKey(&rsaKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	edFile := writeKey("id_ed25519", edKey, "")
	locked := writeKey("locked", edKey, "fixture")
	rsaFile := writeKey("rsa", rsaKey, "")
	cert := &ssh.Certificate{Key: host.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"test"}, ValidBefore: ssh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, host); err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "user-cert.pub")
	if err := os.WriteFile(certPath, ssh.MarshalAuthorizedKey(cert), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		args       []string
		accepted   ssh.PublicKey
		algorithm  string
		probe, ask bool
	}{
		{"one selected file signs on its first request", []string{"-i", edFile}, host.PublicKey(), ssh.KeyAlgoED25519, false, false},
		{"a signed RSA request uses the selected SHA-2 algorithm", []string{"-i", rsaFile}, rsaPublic, ssh.KeyAlgoRSASHA512, false, false},
		{"an encrypted key waits for acceptance before asking", []string{"-i", locked}, host.PublicKey(), ssh.KeyAlgoED25519, true, true},
		{"a rejected encrypted identity stays locked while another key is tried", []string{"-i", locked, "-i", rsaFile}, rsaPublic, ssh.KeyAlgoRSASHA512, true, false},
		{"a certificate and its underlying file keep separate offers", []string{"-i", edFile, "-o", "CertificateFile=" + certPath}, host.PublicKey(), ssh.KeyAlgoED25519, true, false},
		{"default key discovery probes even with one usable key", nil, host.PublicKey(), ssh.KeyAlgoED25519, true, false},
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
					if probe := writes.Load() != atOffer; probe != tc.probe || algorithm != tc.algorithm {
						t.Errorf("key query=%t, signature=%s; want query=%t, signature=%s", probe, algorithm, tc.probe, tc.algorithm)
					}
					return p, nil
				},
			}
			opts := trustFixture(t, &server, host, "", host.PublicKey(), &writes)
			opts.Environment = []string{"HOME=" + dir, "USERPROFILE=" + dir}
			opts.Args = append(opts.Args, "-o", "PreferredAuthentications=publickey", "-o", "PubkeyAcceptedAlgorithms=ssh-ed25519-cert-v01@openssh.com,ssh-ed25519,rsa-sha2-512")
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

type sshReplyCounter struct {
	net.Conn
	writes *atomic.Uint32
}

func (c sshReplyCounter) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

func TestSSHKeepaliveWaitsForInboundSilence(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	opts := sshFixture(t, &ssh.ServerConfig{NoClientAuth: true}, signer, "", signer.PublicKey(), nil, func(conn *ssh.ServerConn, requests <-chan *ssh.Request) {
		// Keep the inbound path active across the first one-second probe interval.
		for range 7 {
			select {
			case req := <-requests:
				result <- fmt.Errorf("unexpected request during inbound traffic: %v", req)
				return
			case <-time.After(200 * time.Millisecond):
			}
			if _, _, err := conn.SendRequest("activity@test", false, nil); err != nil {
				result <- err
				return
			}
		}
		select {
		case req := <-requests:
			if req == nil || req.Type != "keepalive@openssh.com" || !req.WantReply {
				result <- fmt.Errorf("unexpected idle request: %v", req)
				return
			}
			result <- req.Reply(false, nil)
		case <-time.After(3 * time.Second):
			result <- fmt.Errorf("idle connection received no probe")
		}
	})
	opts.Args = append(opts.Args, "-o", "ServerAliveInterval=1")
	client, err := sshio.Dial(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func trustFixture(t *testing.T, config *ssh.ServerConfig, host ssh.Signer, marker string, trusted ssh.PublicKey, writes *atomic.Uint32) sshio.Options {
	t.Helper()
	return sshFixture(t, config, host, marker, trusted, writes, nil)
}

func sshFixture(t *testing.T, config *ssh.ServerConfig, host ssh.Signer, marker string, trusted ssh.PublicKey, writes *atomic.Uint32, serve func(*ssh.ServerConn, <-chan *ssh.Request)) sshio.Options {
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
			if writes != nil {
				raw = sshReplyCounter{raw, writes}
			}
			if conn, _, requests, err := ssh.NewServerConn(raw, config); err == nil {
				if serve != nil {
					serve(conn, requests)
				}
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
