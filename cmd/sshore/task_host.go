package main

import "net"

type taskHostRef struct {
	Route, Hostname, Endpoint string
}

func (host taskHostRef) identity() string {
	if host.Route == "" || host.Route == localInventoryHost {
		return localInventoryHost
	}
	if host.Endpoint != "" {
		return host.Endpoint
	}
	return host.Route
}

func observedTaskHost(s shellView) taskHostRef {
	info := s.HostInfo
	endpoint := info.Address
	if endpoint != "" {
		if info.Port != "" {
			endpoint = net.JoinHostPort(endpoint, info.Port)
		}
		if info.User != "" {
			endpoint = info.User + "@" + endpoint
		}
	}
	return taskHostRef{Route: s.Host, Hostname: info.Hostname, Endpoint: endpoint}
}
