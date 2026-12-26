//go:build windows

package sys

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	wslAPI          = windows.NewLazySystemDLL("api-ms-win-wsl-api-l1-1-0.dll")
	wslIsRegistered = wslAPI.NewProc("WslIsDistributionRegistered")
	wslLaunch       = wslAPI.NewProc("WslLaunch")
)

// IsWSLRegistered reports whether name is a distribution registered for this user.
func IsWSLRegistered(name string) (bool, error) {
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	if err := wslIsRegistered.Find(); err != nil {
		return false, fmt.Errorf("load WSL API: %w", err)
	}
	registered, _, _ := wslIsRegistered.Call(uintptr(unsafe.Pointer(name16)))
	runtime.KeepAlive(name16)
	return registered != 0, nil
}

// WSLDistributions returns the registered names from the per-user WSL registry.
func WSLDistributions() ([]string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Lxss`, registry.READ)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	ids, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, id := range ids {
		distro, err := registry.OpenKey(key, id, registry.READ)
		if err != nil {
			continue
		}
		name, _, nameErr := distro.GetStringValue("DistributionName")
		_ = distro.Close()
		if nameErr == nil && name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// launchWSLProcess starts command in a registered distribution using the provided Windows handles.
// The returned process handle belongs to the caller.
func launchWSLProcess(name, command string, stdin, stdout, stderr windows.Handle) (windows.Handle, error) {
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	var command16 *uint16
	if command != "" {
		command16, err = windows.UTF16PtrFromString(command)
		if err != nil {
			return 0, err
		}
	}
	if err := wslLaunch.Find(); err != nil {
		return 0, fmt.Errorf("load WSL API: %w", err)
	}
	var process windows.Handle
	hresult, _, _ := wslLaunch.Call(uintptr(unsafe.Pointer(name16)), uintptr(unsafe.Pointer(command16)), 1,
		uintptr(stdin), uintptr(stdout), uintptr(stderr), uintptr(unsafe.Pointer(&process)))
	runtime.KeepAlive(name16)
	runtime.KeepAlive(command16)
	runtime.KeepAlive(&process)
	if failedHRESULT(hresult) {
		return 0, hresultError("WslLaunch", hresult)
	}
	return process, nil
}

// Both guest commands take their arguments at launch and read no stdin.
func runWSL(ctx context.Context, name, command string, stdout, stderr io.Writer) (uint32, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	inW.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		return 0, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		outR.Close()
		outW.Close()
		return 0, err
	}
	process, err := launchWSLProcess(name, command, windows.Handle(inR.Fd()), windows.Handle(outW.Fd()), windows.Handle(errW.Fd()))
	if err != nil {
		inR.Close()
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return 0, err
	}
	_ = inR.Close()
	_ = outW.Close()
	_ = errW.Close()
	defer windows.CloseHandle(process)
	defer outR.Close()
	defer errR.Close()

	var copies sync.WaitGroup
	copyStream := func(dst io.Writer, src *os.File) {
		defer copies.Done()
		_, _ = io.Copy(dst, src)
		_ = src.Close()
	}
	copies.Add(2)
	go copyStream(stdout, outR)
	go copyStream(stderr, errR)
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = windows.TerminateProcess(process, 1)
		close(stopped)
	})
	_, err = windows.WaitForSingleObject(process, windows.INFINITE)
	if !stop() {
		<-stopped
	}
	if err != nil {
		return 0, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(process, &code); err != nil {
		return 0, err
	}
	copies.Wait()
	if err := ctx.Err(); err != nil {
		return code, err
	}
	return code, nil
}

// wslUNCPath resolves a distribution path to its Windows WSL share path.
func wslUNCPath(ctx context.Context, distro, remote string) (string, error) {
	if remote == "" {
		remote = "/"
	}
	if remote == "~" || strings.HasPrefix(remote, "~/") {
		var home bytes.Buffer
		command := `sh -lc 'printf %s "$HOME"'`
		code, err := runWSL(ctx, distro, command, &home, io.Discard)
		if err != nil {
			return "", err
		}
		if code != 0 {
			return "", fmt.Errorf("query WSL home directory: command exited with code %d", code)
		}
		base := strings.TrimSpace(home.String())
		if !strings.HasPrefix(base, "/") || strings.ContainsAny(base, "\x00\r\n") {
			return "", fmt.Errorf("WSL returned an invalid home directory")
		}
		if remote == "~" {
			remote = base
		} else {
			remote = path.Join(base, strings.TrimPrefix(remote, "~/"))
		}
	}
	if !strings.HasPrefix(remote, "/") || strings.ContainsAny(remote, "\x00\r\n") {
		return "", fmt.Errorf("WSL mount path must be absolute, ~ or ~/PATH")
	}
	clean := path.Clean(remote)
	root := `\\wsl.localhost\` + distro
	if clean == "/" {
		return root, nil
	}
	return root + `\` + strings.ReplaceAll(strings.TrimPrefix(clean, "/"), "/", `\`), nil
}

func failedHRESULT(value uintptr) bool { return uint32(value)&0x80000000 != 0 }

func hresultError(operation string, value uintptr) error {
	return fmt.Errorf("%s failed with HRESULT 0x%08x", operation, uint32(value))
}

// The launch pipe carries only the private offer from acceptHost.
// The socket owns the guest after the caller's startup deadline expires.
type wslGuestConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *wslGuestConn) Close() error {
	err := c.Conn.Close()
	c.cancel()
	return err
}

func DialWSL(ctx context.Context, distro, command string, diagnostic io.Writer) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r, w := io.Pipe()
	defer r.Close()
	if diagnostic == nil {
		diagnostic = io.Discard
	}
	go func() {
		code, err := runWSL(lifetime, distro, command, w, diagnostic)
		if err == nil && code != 0 {
			err = fmt.Errorf("guest dial exited with status %d", code)
		}
		w.CloseWithError(err)
	}()
	stop := context.AfterFunc(ctx, func() { r.CloseWithError(ctx.Err()); cancel() })
	var offer [37 + 4 + 32 + 32]byte
	_, err := io.ReadFull(r, offer[:])
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("read WSL offer: %w", err)
	}
	if offer[36] != '\n' {
		cancel()
		return nil, fmt.Errorf("invalid WSL VM identifier")
	}
	vm, err := guid.FromString(string(offer[:36]))
	if err != nil {
		cancel()
		return nil, err
	}
	port := binary.LittleEndian.Uint32(offer[37:41])
	socket, err := winio.Dial(ctx, &winio.HvsockAddr{VMID: vm, ServiceID: winio.VsockServiceID(port)})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect WSL VSOCK: %w", err)
	}
	conn := &wslGuestConn{socket, cancel}
	stop = context.AfterFunc(ctx, func() { conn.Close() })
	var proof [32]byte
	if _, err = io.ReadFull(conn, proof[:]); err == nil {
		if subtle.ConstantTimeCompare(proof[:], offer[41:73]) != 1 {
			err = os.ErrPermission
		} else {
			var n int
			n, err = conn.Write(offer[73:])
			if err == nil && n != 32 {
				err = io.ErrShortWrite
			}
		}
	}
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("authenticate WSL VSOCK: %w", err)
	}
	return conn, nil
}

func LaunchInteractiveWSL(distro, command string) (uint32, error) {
	start := wslAPI.NewProc("WslLaunchInteractive")
	if err := start.Find(); err != nil {
		return 0, err
	}
	name, err := windows.UTF16PtrFromString(distro)
	if err != nil {
		return 0, err
	}
	var program *uint16
	if command != "" {
		program, err = windows.UTF16PtrFromString(command)
		if err != nil {
			return 0, err
		}
	}
	var code uint32
	hr, _, _ := start.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(program)), 1, uintptr(unsafe.Pointer(&code)))
	if failedHRESULT(hr) {
		return 0, hresultError("WslLaunchInteractive", hr)
	}
	return code, nil
}
