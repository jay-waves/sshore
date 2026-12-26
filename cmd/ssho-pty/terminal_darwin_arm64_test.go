package main

import (
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTerminalReapsChild(t *testing.T) {
	for _, program := range []string{"/usr/bin/true", "/bin/cat"} {
		t.Run(program, func(t *testing.T) {
			child, err := Start(Config{Program: program, Size: Size{80, 24}})
			if err != nil {
				t.Fatal(err)
			}
			defer child.Close()
			done := make(chan struct{})
			go func() {
				if program == "/bin/cat" {
					child.Close()
				}
				child.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(8 * time.Second):
				t.Fatal("child wait hung")
			}
			if _, err := unix.Wait4(child.PID(), nil, unix.WNOHANG, nil); !errors.Is(err, unix.ECHILD) {
				t.Fatalf("child not reaped: %v", err)
			}
		})
	}
}
