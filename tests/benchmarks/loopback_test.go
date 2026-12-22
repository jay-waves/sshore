package benchmarks

import (
	"io"
	"net"
	"testing"
)

func BenchmarkRawLoopbackBulk(b *testing.B) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer listener.Close()
	sender, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	defer sender.Close()
	receiver, err := listener.Accept()
	if err != nil {
		b.Fatal(err)
	}
	defer receiver.Close()
	const size = 4 << 20
	payload := make([]byte, 32<<10)
	b.SetBytes(size)
	b.ResetTimer()
	for range b.N {
		done := make(chan error, 1)
		go func() { _, err := io.CopyN(io.Discard, receiver, size); done <- err }()
		for n := 0; n < size; n += len(payload) {
			if _, err := sender.Write(payload); err != nil {
				b.Fatal(err)
			}
		}
		if err := <-done; err != nil {
			b.Fatal(err)
		}
	}
}
