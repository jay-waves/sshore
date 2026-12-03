package main

import (
	"fmt"
	"net"
)

func (*shellTask) relayResourceRoute(net.Conn, message) error {
	return fmt.Errorf("Windows hosted shells do not support nested routes")
}
