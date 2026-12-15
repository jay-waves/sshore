//go:build integration && windows && amd64

package tests_test

import (
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
	"github.com/jay-waves/sshore/internal/native"
	"github.com/jay-waves/sshore/internal/tun"
	"golang.org/x/sys/windows"
)

func TestWindowsNativeRuntime(t *testing.T) {
	if err := sftp.CheckPlatform(); err != nil {
		t.Fatal(err)
	}
	// WinDivert compiles filters before opening the device. A syntax error
	// exercises the shared DLL and Win32 error propagation without elevation.
	driver, err := native.OpenDivert("(", 0)
	if err == nil {
		driver.Close()
		t.Fatal("invalid WinDivert filter accepted")
	}
	if !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		t.Fatalf("invalid filter: %v", err)
	}
}

func TestWinDivertBatchLoopback(t *testing.T) {
	if os.Getenv("SSHO_TEST_WINDIVERT") != "1" {
		t.Skip("requires an elevated test executable beside the native DLL and signed driver")
	}
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sender, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	filter := fmt.Sprintf("outbound and loopback and ip and udp and udp.SrcPort == %d and udp.DstPort == %d",
		sender.LocalAddr().(*net.UDPAddr).Port, listener.LocalAddr().(*net.UDPAddr).Port)
	result, dispose, err := tun.ReinjectionProbe(filter)
	if err != nil {
		t.Fatal(err)
	}
	defer dispose()
	const payload = "ssho WinDivert smoke"
	if _, err := sender.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WinDivert did not capture the UDP packet")
	}
	if err := listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var reply [64]byte
	n, _, err := listener.ReadFromUDP(reply[:])
	if err != nil || string(reply[:n]) != payload {
		t.Fatalf("reinjected UDP payload %q: %v", reply[:n], err)
	}
}

func TestWinDivertVirtualAddress(t *testing.T) {
	if os.Getenv("SSHO_TEST_WINDIVERT") != "1" {
		t.Skip("requires elevated WinDivert fixture")
	}
	checkVirtualAddress(t, false)
}
