//go:build windows && amd64

package tun

import (
	"fmt"
	"sync"

	"github.com/jay-waves/sshore/internal/native"
	"golang.org/x/sys/windows"
)

const divertBatchSize = 64
const divertMaxPacketSize = 40 + 0xffff

type divertPacket = native.DivertPacket

type divertDriver struct {
	*native.Divert
	priority int16
	once     sync.Once
	done     chan struct{}
}

func openDivert(filter string, priority int16) (*divertDriver, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return nil, fmt.Errorf("WinDivert requires administrator rights; run the account daemon elevated")
	}
	driver, err := native.OpenDivert(filter, priority)
	if err != nil {
		return nil, err
	}
	return &divertDriver{Divert: driver, priority: priority, done: make(chan struct{})}, nil
}

func (d *divertDriver) dispose() {
	d.once.Do(func() {
		// Let the reader finish reinjecting queued packets before closing.
		// If shutdown fails, close immediately to unblock a pending receive.
		if d.Shutdown() != nil {
			d.Close()
			<-d.done
			return
		}
		<-d.done
		d.Close()
	})
}
