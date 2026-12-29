package ssh

import (
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"fmt"
	"io"
	"net"

	"github.com/jay-waves/sshore/internal/wsl"
	cryptossh "golang.org/x/crypto/ssh"
)

// DialWSL uses the private VSOCK bootstrap to pin one-time SSH public keys.
// No keys are read from the user's SSH configuration or written to disk.
func DialWSL(ctx context.Context, distro, executable string, diagnostic io.Writer) (*Client, error) {
	conn, err := wsl.Dial(ctx, distro, executable+" dial --vsock", diagnostic)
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

func readWSLKey(conn net.Conn) (cryptossh.PublicKey, error) {
	// SSH strings for the algorithm and public key.
	text := make([]byte, base64.StdEncoding.EncodedLen(8+len(cryptossh.KeyAlgoMLDSA65)+mldsa.MLDSA65PublicKeySize))
	if _, err := io.ReadFull(conn, text[:]); err != nil {
		return nil, fmt.Errorf("read WSL peer key: %w", err)
	}
	blob, err := base64.StdEncoding.DecodeString(string(text[:]))
	if err != nil {
		return nil, err
	}
	peer, err := cryptossh.ParsePublicKey(blob)
	if err != nil {
		return nil, err
	}
	if peer.Type() != cryptossh.KeyAlgoMLDSA65 {
		return nil, fmt.Errorf("unexpected WSL key type %q", peer.Type())
	}
	return peer, nil
}

func sendWSLKey(conn net.Conn) (cryptossh.Signer, error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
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
	return signer, nil
}

// AcceptWSL exchanges ephemeral keys on the guest side of the private VSOCK.
func AcceptWSL(conn net.Conn) (*cryptossh.ServerConn, <-chan cryptossh.NewChannel, error) {
	host, err := sendWSLKey(conn)
	if err != nil {
		return nil, nil, err
	}
	peer, err := readWSLKey(conn)
	if err != nil {
		return nil, nil, err
	}
	return Accept(conn, host, "ssho", peer)
}

func guestHandshake(conn net.Conn, distro string) (*Client, error) {
	peer, err := readWSLKey(conn)
	if err != nil {
		return nil, err
	}
	signer, err := sendWSLKey(conn)
	if err != nil {
		return nil, err
	}
	config := &cryptossh.ClientConfig{
		Config:            TransportSuite(),
		HostKeyAlgorithms: []string{cryptossh.KeyAlgoMLDSA65},
		User:              "ssho",
		HostKeyCallback:   cryptossh.FixedHostKey(peer),
		Auth:              []cryptossh.AuthMethod{cryptossh.PublicKeys(signer)},
	}
	raw, channels, requests, err := cryptossh.NewClientConn(conn, "ssho-dial:22", config)
	if err != nil {
		return nil, err
	}
	return &Client{transport: cryptossh.NewClient(raw, channels, requests), destination: Destination{Host: distro}}, nil
}
