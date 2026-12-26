package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/wsl"
)

func platformFlags(o *options) {
	flag.Func("plain-wsl", "Launch an interactive WSL distribution [-- COMMAND [ARG...]]", func(name string) error {
		o.interactive = func() error { return plainWSL(name) }
		return nil
	})
}
func (o *options) connect() (net.Conn, error) { return pipes{os.Stdin}, nil }
func plainWSL(distro string) error {
	args := flag.Args()
	command := ""
	if len(args) > 0 {
		if args[0] == "" {
			return fmt.Errorf("missing command")
		}
		words := make([]string, len(args))
		for i, arg := range args {
			words[i] = sys.QuotePOSIX(arg)
		}
		command = "sh -lc " + sys.QuotePOSIX(strings.Join(words, " "))
	}
	code, err := wsl.LaunchInteractive(distro, command)
	if err != nil {
		return err
	}
	os.Exit(int(code))
	return nil
}
