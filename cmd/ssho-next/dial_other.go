//go:build !linux

package main

func runDial(cliArguments) error { return usage("--vsock requires a Linux guest") }
