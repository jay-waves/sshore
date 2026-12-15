package linux

import (
	"errors"

	"net"
	"net/netip"
	"strconv"
)

// udpSessionKey includes the kernel socket cookie, not just the source
// endpoint. UDP ports can be reused while an older SOCKS association is still
// draining, and SO_REUSEPORT permits the same endpoint to be shared. Treating
// those sockets as one session can cross-wire process identity and replies.
type udpSessionKey struct {
	network string
	peer    netip.AddrPort
	cookie  uint64
}

func parseRedirectListenPort(address string) (uint16, error) {
	if address == "" {
		return 0, nil
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return 0, errors.New("linux redirect listen address must be loopback IP:port")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.IsLoopback() {
		return 0, errors.New("linux redirect listeners may use only a numeric loopback address")
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return 0, errors.New("linux redirect listen port must be between 0 and 65535")
	}
	return uint16(port), nil
}

func makeUDPSessionKey(network string, peer netip.AddrPort, cookie uint64) udpSessionKey {
	return udpSessionKey{
		network: network,
		peer:    netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port()),
		cookie:  cookie,
	}
}
