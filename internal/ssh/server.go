package ssh

import (
	"bytes"
	"net"
	"os"

	cryptossh "golang.org/x/crypto/ssh"
)

// TransportSuite returns the only supported SSH transport. ChaCha20-Poly1305
// authenticates packets itself. The MAC name fills the SSH negotiation field.
func TransportSuite() cryptossh.Config {
	return cryptossh.Config{
		KeyExchanges: []string{cryptossh.KeyExchangeMLKEM768X25519},
		Ciphers:      []string{cryptossh.CipherChaCha20Poly1305},
		MACs:         []string{cryptossh.HMACSHA256},
	}
}

// Accept authenticates one user and pinned key. The caller owns the server
// connection and decides which channel types the endpoint supports.
func Accept(conn net.Conn, host cryptossh.Signer, user string, allowed cryptossh.PublicKey) (*cryptossh.ServerConn, <-chan cryptossh.NewChannel, error) {
	if host.PublicKey().Type() != cryptossh.KeyAlgoMLDSA65 || allowed.Type() != cryptossh.KeyAlgoMLDSA65 {
		return nil, nil, os.ErrPermission
	}
	key := allowed.Marshal()
	config := &cryptossh.ServerConfig{
		Config:                  TransportSuite(),
		PublicKeyAuthAlgorithms: []string{cryptossh.KeyAlgoMLDSA65},
		PublicKeyCallback: func(meta cryptossh.ConnMetadata, k cryptossh.PublicKey) (*cryptossh.Permissions, error) {
			if meta.User() != user || !bytes.Equal(k.Marshal(), key) {
				return nil, os.ErrPermission
			}
			return nil, nil
		},
	}
	config.AddHostKey(host)
	server, channels, requests, err := cryptossh.NewServerConn(conn, config)
	if err != nil {
		return nil, nil, err
	}
	go cryptossh.DiscardRequests(requests)
	return server, channels, nil
}
