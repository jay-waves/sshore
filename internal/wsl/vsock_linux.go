package wsl

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

// Match the private launch offer in common/vsock_offer.hpp. The listener is single-use.
func AcceptHost() (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	if err = unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: unix.VMADDR_PORT_ANY}); err != nil {
		return nil, err
	}
	if err = unix.Listen(fd, 1); err != nil {
		return nil, err
	}
	addr, err := unix.Getsockname(fd)
	if err != nil {
		return nil, err
	}
	var offer [68]byte
	binary.LittleEndian.PutUint32(offer[:], addr.(*unix.SockaddrVM).Port)
	rand.Read(offer[4:])
	info := exec.Command("wslinfo", "--vm-id")
	info.Stdout = os.Stdout
	if err = info.Run(); err != nil {
		return nil, err
	}
	if _, err = os.Stdout.Write(offer[:]); err != nil {
		return nil, err
	}
	if err = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 10}); err != nil {
		return nil, err
	}
	peer, from, err := unix.Accept4(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
	if err != nil {
		return nil, err
	}
	if from.(*unix.SockaddrVM).CID != unix.VMADDR_CID_HOST {
		unix.Close(peer)
		return nil, os.ErrPermission
	}
	f := os.NewFile(uintptr(peer), "vsock")
	if err = f.SetDeadline(time.Now().Add(10 * time.Second)); err == nil {
		_, err = f.Write(offer[4:36])
	}
	var proof [32]byte
	if err == nil {
		_, err = io.ReadFull(f, proof[:])
	}
	if err == nil && subtle.ConstantTimeCompare(proof[:], offer[36:]) != 1 {
		err = os.ErrPermission
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return guestSocket{f}, nil
}

type guestSocket struct{ *os.File }

func (guestSocket) LocalAddr() net.Addr  { return &net.UnixAddr{Name: "guest", Net: "vsock"} }
func (guestSocket) RemoteAddr() net.Addr { return &net.UnixAddr{Name: "host", Net: "vsock"} }
