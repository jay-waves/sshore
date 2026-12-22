package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// Match the private launch offer in common/vsock.cpp. The listener is single-use.
func acceptHost() (*os.File, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	if err = unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: unix.VMADDR_PORT_ANY}); err != nil {
		return nil, err
	}
	if err = unix.Listen(fd, 1); err != nil {
		return nil, err
	}
	addr, err := unix.Getsockname(fd)
	if err != nil {
		return nil, err
	}
	var offer [68]byte
	binary.LittleEndian.PutUint32(offer[:], addr.(*unix.SockaddrVM).Port)
	rand.Read(offer[4:])
	info := exec.Command("wslinfo", "--vm-id")
	info.Stdout = os.Stdout
	if err = info.Run(); err != nil {
		return nil, err
	}
	if err = writeFull(os.Stdout, offer[:]); err != nil {
		return nil, err
	}
	if err = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 10}); err != nil {
		return nil, err
	}
	peer, from, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
	if err != nil {
		return nil, err
	}
	if from.(*unix.SockaddrVM).CID != unix.VMADDR_CID_HOST {
		unix.Close(peer)
		return nil, os.ErrPermission
	}
	f := os.NewFile(uintptr(peer), "vsock")
	if err = f.SetDeadline(time.Now().Add(10 * time.Second)); err == nil {
		err = writeFull(f, offer[4:36])
	}
	var proof [32]byte
	if err == nil {
		_, err = io.ReadFull(f, proof[:])
	}
	if err == nil && subtle.ConstantTimeCompare(proof[:], offer[36:]) != 1 {
		err = os.ErrPermission
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type guestSocket struct{ *os.File }

func (guestSocket) LocalAddr() net.Addr  { return &net.UnixAddr{Name: "guest", Net: "vsock"} }
func (guestSocket) RemoteAddr() net.Addr { return &net.UnixAddr{Name: "host", Net: "vsock"} }

func serveVSock() error {
	f, err := acceptHost()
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
	conn, channels, requests, err := ssh.NewServerConn(guestSocket{f}, config)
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
