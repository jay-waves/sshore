package ssh

import (
	"bytes"
	"net"
	"os"

	cryptossh "golang.org/x/crypto/ssh"
)

// Accept authenticates one user and pinned key. The caller owns the server
// connection and decides which channel types the endpoint supports.
func Accept(conn net.Conn, host cryptossh.Signer, user string, allowed cryptossh.PublicKey) (*cryptossh.ServerConn, <-chan cryptossh.NewChannel, error) {
	key := allowed.Marshal()
	config := &cryptossh.ServerConfig{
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
