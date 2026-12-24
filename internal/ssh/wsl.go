package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"

	"github.com/jay-waves/sshore/internal/sys"
	cryptossh "golang.org/x/crypto/ssh"
)

// DialWSL uses the private VSOCK bootstrap to pin one-time SSH public keys.
// No keys are read from the user's SSH configuration or written to disk.
func DialWSL(ctx context.Context, distro, executable string, diagnostic io.Writer) (*Client, error) {
	conn, err := sys.DialWSL(ctx, distro, executable+" dial --vsock", diagnostic)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	client, err := guestHandshake(conn, distro)
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return client, nil
}

func guestHandshake(conn net.Conn, distro string) (*Client, error) {
	// Base64 of an SSH Ed25519 public key, matching the guest dial endpoint.
	var host [68]byte
	if _, err := io.ReadFull(conn, host[:]); err != nil {
		return nil, fmt.Errorf("read WSL host key: %w", err)
	}
	blob, err := base64.StdEncoding.DecodeString(string(host[:]))
	if err != nil {
		return nil, err
	}
	peer, err := cryptossh.ParsePublicKey(blob)
	if err != nil {
		return nil, err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := cryptossh.NewSignerFromKey(key)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(conn, base64.StdEncoding.EncodeToString(signer.PublicKey().Marshal())); err != nil {
		return nil, err
	}
	config := &cryptossh.ClientConfig{
		User: "ssho", HostKeyCallback: cryptossh.FixedHostKey(peer),
		Auth: []cryptossh.AuthMethod{cryptossh.PublicKeys(signer)},
	}
	raw, channels, requests, err := cryptossh.NewClientConn(conn, "ssho-dial:22", config)
	if err != nil {
		return nil, err
	}
	return &Client{transport: cryptossh.NewClient(raw, channels, requests), destination: Destination{Host: distro}}, nil
}
