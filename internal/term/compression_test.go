package term

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func TestOutputPreservesWriteBoundariesAndBinaryData(t *testing.T) {
	var wire, want bytes.Buffer
	out := NewOutputWriter(&wire)
	for _, p := range [][]byte{
		[]byte("$ "), {outputEscape}, bytes.Repeat([]byte{outputEscape}, minBlock-1),
		bytes.Repeat([]byte("a"), minBlock-1),
		bytes.Repeat([]byte{outputEscape}, minBlock), bytes.Repeat([]byte("log\n"), outputBlock+1),
	} {
		previous := wire.Len()
		n, err := out.Write(p)
		if err != nil || n != len(p) || wire.Len() == previous {
			t.Fatalf("write of %d bytes returned %d, %v; wire gained %d", len(p), n, err, wire.Len()-previous)
		}
		encoded := wire.Bytes()[previous:]
		switch {
		case len(p) < minBlock && !bytes.Contains(p, []byte{outputEscape}):
			if !bytes.Equal(encoded, p) {
				t.Fatal("a short literal acquired framing")
			}
		case len(p) >= minBlock:
			if len(encoded) >= len(p) || encoded[0] != outputEscape || encoded[1] != 1 {
				t.Fatal("repetitive output did not use a compressed record")
			}
		}
		want.Write(p)
	}
	got := make([]byte, want.Len())
	_, err := io.ReadFull(NewOutputReader(bytes.NewReader(wire.Bytes())), got)
	if err != nil || !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("reading mixed output into a single buffer: %v", err)
	}
	if err := iotest.TestReader(NewOutputReader(iotest.OneByteReader(&wire)), want.Bytes()); err != nil {
		t.Fatal(err)
	}
}

func TestOutputRejectsIncompleteAndOversizedRecords(t *testing.T) {
	for _, wire := range [][]byte{
		{outputEscape}, {outputEscape, 0, 0, 2}, {outputEscape, 0, 0, 2, 'x'},
		{outputEscape, 2, 0, 1, 'x'}, {outputEscape, 0, 0, 0}, {outputEscape, 0, 0x20, 1},
		{outputEscape, 1, 0, 2, 0x81, 0x40}, // decoded size 8193
		{outputEscape, 1, 0, 1, 1},          // one decoded byte promised, no body
	} {
		got, err := io.ReadAll(NewOutputReader(bytes.NewReader(wire)))
		if err == nil || len(got) != 0 {
			t.Errorf("wire %x produced %d bytes, %v", wire, len(got), err)
		}
	}
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestOutputShortWriteDoesNotAcknowledgeTheRecord(t *testing.T) {
	n, err := NewOutputWriter(shortWriter{}).Write(bytes.Repeat([]byte("z"), minBlock))
	if n != 0 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("got %d, %v", n, err)
	}
}
