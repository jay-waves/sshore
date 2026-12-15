package ssh

import (
	"encoding/binary"
	"io"
	"net"

	"github.com/xtaci/smux"
)

// Stream is a reliable, ordered child stream. CloseWrite sends EOF while
// allowing the peer to continue sending. WriteTo relays received buffers directly.
type Stream interface {
	net.Conn
	io.WriterTo
	CloseWrite() error
}

// StreamMux owns a reliable transport and all its child streams.
type StreamMux struct{ session *smux.Session }

func NewStreamMux(transport io.ReadWriteCloser, initiator bool) (*StreamMux, error) {
	return newStreamMux(transport, initiator, 512<<10, 4<<20)
}

// NewTunnelMux gives busy TCP and UDP flows more room to cover a network
// round trip. smux charges received bytes on demand, not per open stream.
func NewTunnelMux(transport io.ReadWriteCloser, initiator bool) (*StreamMux, error) {
	return newStreamMux(transport, initiator, 2<<20, 32<<20)
}

func newStreamMux(transport io.ReadWriteCloser, initiator bool, window, budget int) (*StreamMux, error) {
	config := smux.DefaultConfig()
	config.Version = 2
	config.MaxStreamBuffer = window
	config.MaxReceiveBuffer = budget
	open := smux.Server
	if initiator {
		open = smux.Client
	}
	session, err := open(transport, config)
	if err != nil {
		return nil, err
	}
	return &StreamMux{session}, nil
}

func (m *StreamMux) OpenStream() (Stream, error) {
	stream, err := m.session.OpenStream()
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (m *StreamMux) AcceptStream() (Stream, error) {
	stream, err := m.session.AcceptStream()
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (m *StreamMux) Close() error { return m.session.Close() }

// Datagram preserves message boundaries over a reliable, ordered stream.
// Use one reader and one writer. The caller owns the stream and its deadlines.
type Datagram struct {
	stream Stream
	header [2]byte
}

func NewDatagram(stream Stream) *Datagram { return &Datagram{stream: stream} }

// ReadPacket consumes the header before checking payload capacity. After any
// read error the caller must close the stream.
func (d *Datagram) ReadPacket(payload []byte) (int, error) {
	if _, err := io.ReadFull(d.stream, d.header[:]); err != nil {
		return 0, err
	}
	n := int(binary.BigEndian.Uint16(d.header[:]))
	if n > len(payload) {
		return 0, io.ErrShortBuffer
	}
	return io.ReadFull(d.stream, payload[:n])
}

// DatagramPacket reserves framing space so WritePacket can send one contiguous
// slice. A failed write may have left the packet in the mux's send queue.
type DatagramPacket struct{ frame []byte }

func NewDatagramPacket(size int) *DatagramPacket {
	return &DatagramPacket{frame: make([]byte, size+5)}
}

func (p *DatagramPacket) Payload() []byte { return p.frame[5:] }

// OpeningFrame prepends the three-byte tunnel request and datagram length
// without moving the payload. The caller owns the packet through Write.
func (p *DatagramPacket) OpeningFrame(request [3]byte, size int) []byte {
	frame := p.frame[:5+size]
	copy(frame, request[:])
	binary.BigEndian.PutUint16(frame[3:], uint16(size))
	return frame
}

func (d *Datagram) WritePacket(packet *DatagramPacket, size int) error {
	if size < 0 || size > len(packet.Payload()) || size > 65535 {
		return io.ErrShortBuffer
	}
	frame := packet.frame[3 : 5+size]
	binary.BigEndian.PutUint16(frame, uint16(size))
	n, err := d.stream.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	return err
}
