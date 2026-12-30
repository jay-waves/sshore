// Linux helper for the Windows WSL integration tests.
package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	if os.Args[1] == "udp" {
		c, err := net.ListenPacket("udp4", "127.0.0.2:0")
		check(err)
		defer c.Close()
		fmt.Println("-", c.LocalAddr().(*net.UDPAddr).Port)
		go func() {
			var buf [128]byte
			n, addr, err := c.ReadFrom(buf[:])
			if err == nil {
				_, _ = c.WriteTo(buf[:n], addr)
			}
		}()
	} else {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		check(err)
		defer ln.Close()
		fmt.Println("-", ln.Addr().(*net.TCPAddr).Port)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					if _, err := io.Copy(c, c); err != nil {
						log.Print(err)
					}
				}()
			}
		}()
	}
	io.Copy(io.Discard, os.Stdin)
}
