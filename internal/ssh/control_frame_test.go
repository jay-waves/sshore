package ssh

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestControlFrameLeavesBinaryPayloadUnread(t *testing.T) {
	const body = "a\nb"
	const payload = "\x00\n\xff"
	var wire bytes.Buffer
	if err := WriteControlFrame(&wire, []byte(body), len(body)); err != nil {
		t.Fatal(err)
	}
	if wire.String() != "\x00\x00\x00\x03"+body {
		t.Fatalf("unexpected frame %x", wire.Bytes())
	}
	wire.WriteString(payload)
	frame, err := ReadControlFrame(iotest.OneByteReader(&wire), len(body))
	if err != nil || string(frame) != body || wire.String() != payload {
		t.Fatalf("frame %q, error %v, remaining %q", frame, err, wire.Bytes())
	}
}

func TestControlFrameRejectsInvalidLengths(t *testing.T) {
	for _, input := range []string{"\x00\x00", "\x00\x00\x00\x02", "\x00\x00\x00\x02a"} {
		if _, err := ReadControlFrame(strings.NewReader(input), 2); err != io.ErrUnexpectedEOF {
			t.Fatalf("truncated frame %x: %v", input, err)
		}
	}
	stream := strings.NewReader("\xff\xff\xff\xffdata")
	if _, err := ReadControlFrame(stream, 2); err == nil || stream.Len() != 4 {
		t.Fatal("oversized frame must be rejected before reading the body")
	}
}
