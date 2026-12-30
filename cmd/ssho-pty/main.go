package main

import (
	"fmt"
	"os"

	"github.com/jay-waves/sshore/internal/pty"
)

type pipes struct{ *os.File }

func (pipes) Write(b []byte) (int, error) { return os.Stdout.Write(b) }

func main() {
	if len(os.Args) != 2 || os.Args[1] != "--stdio" {
		fmt.Fprintln(os.Stderr, "usage: ssho-pty --stdio")
		os.Exit(2)
	}
	if err := pty.Serve(pipes{os.Stdin}, serveSession); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
