package packetstream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

type wireTestStream struct {
	io.Reader
	io.Writer
}

func (wireTestStream) Close() error { return nil }

func TestSFTPWirePreservesDirectoryBudgetAcrossPackets(t *testing.T) {
	const id = 1
	var replies bytes.Reader
	wire := New(wireTestStream{Reader: &replies, Writer: io.Discard}, Limits{DirectoryEntries: 1}, false)
	request, payload, err := (&sshfx.ReadDirPacket{Handle: "directory"}).MarshalPacket(id, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The limiter counts NAME entries before the client parses the entries.
	reply := binary.BigEndian.AppendUint32(nil, 9)
	reply = append(reply, byte(sshfx.PacketTypeName))
	reply = binary.BigEndian.AppendUint32(reply, id)
	reply = binary.BigEndian.AppendUint32(reply, 1)
	for _, want := range []sshfx.PacketType{sshfx.PacketTypeName, sshfx.PacketTypeStatus} {
		if err := wire.WriteSFTPPacket(request, payload); err != nil {
			t.Fatal(err)
		}
		replies.Reset(reply)
		var response sshfx.RawPacket
		if err := response.ReadSSHFXPFrom(wire, nil, 1024); err != nil {
			t.Fatal(err)
		}
		if response.PacketType != want || response.RequestID != id {
			t.Fatalf("response type %v, request ID %d", response.PacketType, response.RequestID)
		}
	}
}

func TestDirectoryChangeDoesNotAcknowledgeRequestZero(t *testing.T) {
	// The request counter can wrap. An event's zero field is never a reply ID.
	wire := New(wireTestStream{Writer: io.Discard}, Limits{}, true)
	request, payload, err := (&sshfx.StatPacket{Path: "/"}).MarshalPacket(0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteSFTPPacket(request, payload); err != nil {
		t.Fatal(err)
	}
	event := []byte{byte(sshfx.PacketTypeDirectoryChange), 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := wire.FilterSFTPPacket(event); err != nil {
		t.Fatal(err)
	}
	if totals, pending, _ := wire.Stats(); pending != 1 || totals[sshfx.PacketTypeStat].Completed != 0 {
		t.Fatal("directory event completed a file request")
	}
}

func TestSFTPWireWritesOriginalPayload(t *testing.T) {
	data := []byte("file data")
	writer := &payloadWriter{data: data}
	wire := New(wireTestStream{Writer: writer}, Limits{}, false)
	header, payload, err := (&sshfx.WritePacket{Handle: "file", Data: data}).MarshalPacket(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteSFTPPacket(header, payload); err != nil {
		t.Fatal(err)
	}
	if !writer.reused {
		t.Fatal("transport did not receive the original data slice")
	}
}

type payloadWriter struct {
	data   []byte
	reused bool
}

func (w *payloadWriter) Write(p []byte) (int, error) {
	if bytes.Equal(p, w.data) {
		w.reused = &p[0] == &w.data[0]
	}
	return len(p), nil
}

type vectorStream struct {
	wireTestStream
	data  []byte
	calls int
	short bool
}

func (s *vectorStream) WriteBuffers(parts [][]byte) (int, error) {
	s.calls++
	if len(parts) != 2 || len(parts[1]) == 0 || &parts[1][0] != &s.data[0] {
		return 0, errors.New("lost original payload")
	}
	if s.short {
		return len(parts[0]), nil
	}
	return len(parts[0]) + len(parts[1]), nil
}

func TestSFTPWireWritesAnAdmittedPacketAsOneVector(t *testing.T) {
	stream := &vectorStream{data: []byte("file data")}
	wire := New(stream, Limits{}, false)
	request := &sshfx.WritePacket{Handle: "file", Data: stream.data}
	header, payload, err := request.MarshalPacket(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteSFTPPacket(header, payload); err != nil || stream.calls != 1 {
		t.Fatalf("packet took %d vector writes, %v", stream.calls, err)
	}
	stream.short = true
	header, payload, err = request.MarshalPacket(2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.WriteSFTPPacket(header, payload); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short packet write returned %v", err)
	}
}
