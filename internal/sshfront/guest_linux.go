package sshfront

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/wsl"
	"golang.org/x/crypto/ssh"
)

type Handler func(context.Context, io.Reader, io.Writer, io.Writer) (int, error)

func ServeVSock(handlers map[string]Handler) error {
	f, err := wsl.AcceptHost()
	if err != nil {
		return err
	}
	defer f.Close()
	conn, channels, err := sshio.AcceptWSL(f)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = f.SetDeadline(time.Time{}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for ch := range channels {
		switch ch.ChannelType() {
		case "session":
			go serveDialChannel(ch, handlers)
		case "direct-tcpip":
			go forwardLoopback(ctx, ch)
		default:
			ch.Reject(ssh.UnknownChannelType, "unsupported channel")
		}
	}
	return nil
}

func serveDialChannel(open ssh.NewChannel, handlers map[string]Handler) {
	ch, requests, err := open.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for req := range requests {
		var execRequest struct{ Command string }
		if req.Type != "exec" || ssh.Unmarshal(req.Payload, &execRequest) != nil || handlers[execRequest.Command] == nil {
			req.Reply(false, nil)
			continue
		}
		if req.Reply(true, nil) != nil {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			// Channel close ends requests. Stdin EOF alone does not.
			ssh.DiscardRequests(requests)
			cancel()
		}()
		status, err := handlers[execRequest.Command](ctx, ch, ch, ch.Stderr())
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
	dialer := net.Dialer{Timeout: 10 * time.Second}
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
