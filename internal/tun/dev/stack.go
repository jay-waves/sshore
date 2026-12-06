package dev

import (
	"fmt"
	"time"

	"golang.org/x/time/rate"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

func createStack(device stack.LinkEndpoint, network *Network) (*stack.Stack, error) {
	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocol,
			ipv6.NewProtocol,
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
			icmp.NewProtocol4,
			icmp.NewProtocol6,
		},
	})
	ready := false
	defer func() {
		if !ready {
			s.Close()
		}
	}()
	nicID := s.NextNICID()

	// Install handlers before attaching the TUN endpoint so no flow can arrive
	// before its TCP or UDP forwarder exists.
	tcpForwarder := tcp.NewForwarder(s, 0, 2<<10, func(request *tcp.ForwarderRequest) {
		network.handleTCP(request)
	})
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpForwarder.HandlePacket)
	udpForwarder := udp.NewForwarder(s, network.handleUDP)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpForwarder.HandlePacket)

	ttl := tcpip.DefaultTTLOption(64)
	if err := s.SetNetworkProtocolOption(ipv4.ProtocolNumber, &ttl); err != nil {
		return nil, fmt.Errorf("set IPv4 TTL: %s", err)
	}
	if err := s.SetNetworkProtocolOption(ipv6.ProtocolNumber, &ttl); err != nil {
		return nil, fmt.Errorf("set IPv6 TTL: %s", err)
	}
	if err := s.SetForwardingDefaultAndAllNICs(ipv4.ProtocolNumber, true); err != nil {
		return nil, fmt.Errorf("enable IPv4 forwarding: %s", err)
	}
	if err := s.SetForwardingDefaultAndAllNICs(ipv6.ProtocolNumber, true); err != nil {
		return nil, fmt.Errorf("enable IPv6 forwarding: %s", err)
	}
	s.SetICMPBurst(50)
	s.SetICMPLimit(rate.Limit(1000))

	sendBuffer := tcpip.TCPSendBufferSizeRangeOption{
		Min: tcp.MinBufferSize, Default: tcp.DefaultSendBufferSize, Max: tcp.MaxBufferSize,
	}
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sendBuffer); err != nil {
		return nil, fmt.Errorf("set TCP send buffer range: %s", err)
	}
	receiveBuffer := tcpip.TCPReceiveBufferSizeRangeOption{
		Min: tcp.MinBufferSize, Default: tcp.DefaultReceiveBufferSize, Max: tcp.MaxBufferSize,
	}
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &receiveBuffer); err != nil {
		return nil, fmt.Errorf("set TCP receive buffer range: %s", err)
	}
	congestionControl := tcpip.CongestionControlOption("reno")
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &congestionControl); err != nil {
		return nil, fmt.Errorf("set TCP congestion control: %s", err)
	}
	delay := tcpip.TCPDelayEnabled(false)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &delay); err != nil {
		return nil, fmt.Errorf("disable TCP Nagle delay: %s", err)
	}
	moderateReceiveBuffer := tcpip.TCPModerateReceiveBufferOption(false)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &moderateReceiveBuffer); err != nil {
		return nil, fmt.Errorf("set TCP receive buffer moderation: %s", err)
	}
	sack := tcpip.TCPSACKEnabled(true)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack); err != nil {
		return nil, fmt.Errorf("enable TCP SACK: %s", err)
	}
	recovery := tcpip.TCPRACKLossDetection
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &recovery); err != nil {
		return nil, fmt.Errorf("set TCP loss recovery: %s", err)
	}

	if err := s.CreateNIC(nicID, device); err != nil {
		return nil, fmt.Errorf("create TUN NIC: %s", err)
	}
	if err := s.SetPromiscuousMode(nicID, true); err != nil {
		return nil, fmt.Errorf("enable TUN promiscuous mode: %s", err)
	}
	if err := s.SetSpoofing(nicID, true); err != nil {
		return nil, fmt.Errorf("enable TUN address spoofing: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: nicID},
		{Destination: header.IPv6EmptySubnet, NIC: nicID},
	})
	ready = true
	return s, nil
}

func (n *Network) handleTCP(request *tcp.ForwarderRequest) {
	id := request.ID()
	s, target := n.target(id)
	if s == nil {
		request.Complete(true)
		return
	}
	var wq waiter.Queue
	endpoint, err := request.CreateEndpoint(&wq)
	if err != nil {
		request.Complete(true)
		return
	}
	setTCPKeepalive(endpoint)
	conn := gonet.NewTCPConn(&wq, endpoint)
	if !s.startWorker(func() { s.relayTCP(conn, target) }) {
		_ = conn.Close()
		request.Complete(true)
		return
	}
	request.Complete(false)
}

func (n *Network) handleUDP(request *udp.ForwarderRequest) bool {
	s, target := n.target(request.ID())
	if s == nil {
		return false
	}
	var wq waiter.Queue
	endpoint, err := request.CreateEndpoint(&wq)
	if err != nil {
		return false
	}
	conn := gonet.NewUDPConn(&wq, endpoint)
	if !s.startWorker(func() { s.relayUDP(conn, target) }) {
		_ = conn.Close()
		return false
	}
	return true
}

func setTCPKeepalive(endpoint tcpip.Endpoint) {
	endpoint.SocketOptions().SetKeepAlive(true)
	idle := tcpip.KeepaliveIdleOption(60 * time.Second)
	_ = endpoint.SetSockOpt(&idle)
	interval := tcpip.KeepaliveIntervalOption(30 * time.Second)
	_ = endpoint.SetSockOpt(&interval)
	_ = endpoint.SetSockOptInt(tcpip.KeepaliveCountOption, 9)
}
