// Linux helper for the Windows WSL integration tests.
package main

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"os"

	"golang.org/x/crypto/ssh"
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
		root, err := os.MkdirTemp("", "ssho-keys-")
		check(err)
		defer os.RemoveAll(root)
		for _, key := range []string{"host", "client", "other"} {
			private, err := mldsa.GenerateKey(mldsa.MLDSA65())
			check(err)
			der, err := x509.MarshalPKCS8PrivateKey(private)
			check(err)
			check(os.WriteFile(root+"/"+key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
			pub, err := ssh.NewPublicKey(private.PublicKey())
			check(err)
			check(os.WriteFile(root+"/"+key+".pub", ssh.MarshalAuthorizedKey(pub), 0644))
		}
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		check(err)
		defer ln.Close()
		fmt.Println(root, ln.Addr().(*net.TCPAddr).Port)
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
