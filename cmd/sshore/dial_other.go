//go:build !linux

package main

func serveVSock() error { return usage("--vsock requires a Linux guest") }
