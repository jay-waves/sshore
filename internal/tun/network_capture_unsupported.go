//go:build !linux && (!windows || !amd64)

package tun

func newNetworkCapture(*Network) (networkCapture, bool, error) { return nil, false, nil }
