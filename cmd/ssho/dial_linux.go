package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"

	"encoding/base64"

	"fmt"
	"io"
	"net"
	"os"

	"strconv"
	"time"

	"github.com/jay-waves/sshore/internal/wsl"
	"golang.org/x/crypto/ssh"
)

func serveVSock() error {
	f, err := wsl.AcceptHost()
	if err != nil {
		return err
	}
	defer f.Close()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return err
	}
	if _, err = io.WriteString(f, base64.StdEncoding.EncodeToString(signer.PublicKey().Marshal())); err != nil {
		return err
	}
	var text [68]byte
	if _, err = io.ReadFull(f, text[:]); err != nil {
		return err
	}
	allowed, err := base64.StdEncoding.DecodeString(string(text[:]))
	if err != nil {
		return err
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "ssho" || k.Type() != ssh.KeyAlgoED25519 || !bytes.Equal(k.Marshal(), allowed) {
			return nil, os.ErrPermission
		}
		return nil, nil
	}}
	config.AddHostKey(signer)
	conn, channels, requests, err := ssh.NewServerConn(f, config)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = f.SetDeadline(time.Time{}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ssh.DiscardRequests(requests)
	for ch := range channels {
		switch ch.ChannelType() {
		case "session":
			go serveDialChannel(ch)
		case "direct-tcpip":
			go forwardLoopback(ctx, ch)
		default:
			ch.Reject(ssh.UnknownChannelType, "unsupported channel")
		}
	}
	return nil
}

func serveDialChannel(open ssh.NewChannel) {
	ch, requests, err := open.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for req := range requests {
		var execRequest struct{ Command string }
		if req.Type != "exec" || ssh.Unmarshal(req.Payload, &execRequest) != nil || execRequest.Command != dialCommand {
			req.Reply(false, nil)
			continue
		}
		if req.Reply(true, nil) != nil {
			return
		}
		go ssh.DiscardRequests(requests)
		status, err := commandResult(dispatchDial(ch, ch, ch.Stderr()))
		if err != nil {
			fmt.Fprintln(ch.Stderr(), err)
		}
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
		return
	}
}

func forwardLoopback(ctx context.Context, open ssh.NewChannel) {
	var dst struct {
		Host       string
		Port       uint32
		Origin     string
		OriginPort uint32
	}
	if ssh.Unmarshal(open.ExtraData(), &dst) != nil || dst.Host != "127.0.0.1" || dst.Port == 0 || dst.Port > 65535 {
		open.Reject(ssh.Prohibited, "guest loopback only")
		return
	}
	dialer := net.Dialer{Timeout: requestTimeout}
	conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(dst.Host, strconv.Itoa(int(dst.Port))))
	if err != nil {
		open.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	defer conn.Close()
	ch, requests, err := open.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	go ssh.DiscardRequests(requests)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); io.Copy(conn, ch); conn.(*net.TCPConn).CloseWrite() }()
	io.Copy(ch, conn)
	ch.CloseWrite()
	<-done
}
