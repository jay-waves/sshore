//go:build !linux && (!integration || !windows || !amd64)

package tun

func newTunnel(*Network) (Tunnel, bool, error) { return nil, false, nil }
