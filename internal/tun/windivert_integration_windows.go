//go:build integration && windows && amd64

package tun

import "fmt"

// ReinjectionProbe captures and reinjects one packet for the integration suite.
func ReinjectionProbe(filter string) (<-chan error, func(), error) {
	driver, err := openDivert(filter, 0)
	if err != nil {
		return nil, nil, err
	}
	result := make(chan error, 1)
	go func() {
		defer close(driver.done)
		var packets [divertMaxPacketSize]byte
		var addresses [2]divertPacket
		size, count, err := driver.Receive(packets[:], addresses[:])
		if err == nil && count != 1 {
			err = fmt.Errorf("captured %d packets, want 1", count)
		}
		if err == nil {
			addresses[0].Length = uint32(size)
			err = driver.Send(packets[:size], addresses[:count])
		}
		result <- err
	}()
	return result, driver.dispose, nil
}
