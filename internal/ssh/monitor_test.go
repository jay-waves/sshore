package ssh

import (
	"io"
	"testing"
	"testing/synctest"
	"time"

	cryptossh "golang.org/x/crypto/ssh"
)

type probeConn struct {
	cryptossh.Conn
	closed  chan struct{}
	replies int
}

func (p *probeConn) Close() error { close(p.closed); return nil }
func (p *probeConn) Wait() error  { <-p.closed; return io.EOF }
func (p *probeConn) SendRequest(name string, reply bool, data []byte) (bool, []byte, error) {
	if name != "keepalive@openssh.com" || !reply || len(data) != 0 {
		panic("invalid probe")
	}
	if p.replies > 0 {
		p.replies--
		return false, nil, nil
	}
	return false, nil, p.Wait()
}

func TestProbeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &probeConn{closed: make(chan struct{}), replies: 4}
		c := &Client{transport: &cryptossh.Client{Conn: p}}
		go c.monitor()
		// Four negative replies keep the connection alive. The fifth blocks.
		time.Sleep(119 * time.Second)
		synctest.Wait()
		select {
		case <-p.closed:
			t.Fatal("early disconnect")
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-p.closed:
		default:
			t.Fatal("silent peer still connected")
		}
	})
}
