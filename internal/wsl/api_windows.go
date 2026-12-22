//go:build windows

// Package wsl adapts the Windows Subsystem for Linux API used by ssho.
package wsl

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	api              = windows.NewLazySystemDLL("api-ms-win-wsl-api-l1-1-0.dll")
	isRegistered     = api.NewProc("WslIsDistributionRegistered")
	getConfiguration = api.NewProc("WslGetDistributionConfiguration")
	launch           = api.NewProc("WslLaunch")
	coTaskMemFree    = windows.NewLazySystemDLL("ole32.dll").NewProc("CoTaskMemFree")
)

type configuration struct {
	Version, DefaultUID uint32
}

func getDistribution(name string) (configuration, error) {
	var config configuration
	var flags uint32
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return config, err
	}
	if err := getConfiguration.Find(); err != nil {
		return config, fmt.Errorf("load WSL API: %w", err)
	}
	var environmentArray **byte
	var environmentCount uint32
	hresult, _, _ := getConfiguration.Call(
		uintptr(unsafe.Pointer(name16)),
		uintptr(unsafe.Pointer(&config.Version)),
		uintptr(unsafe.Pointer(&config.DefaultUID)),
		uintptr(unsafe.Pointer(&flags)),
		uintptr(unsafe.Pointer(&environmentArray)),
		uintptr(unsafe.Pointer(&environmentCount)),
	)
	runtime.KeepAlive(name16)
	if failedHRESULT(hresult) {
		return configuration{}, hresultError("WslGetDistributionConfiguration", hresult)
	}
	if environmentArray != nil {
		defer coTaskMemFree.Call(uintptr(unsafe.Pointer(environmentArray)))
		if environmentCount > 0 {
			pointers := unsafe.Slice(environmentArray, int(environmentCount))
			for _, pointer := range pointers {
				if pointer != nil {
					coTaskMemFree.Call(uintptr(unsafe.Pointer(pointer)))
				}
			}
		}
	}
	return config, nil
}

// IsRegistered reports whether name is a distribution registered for this user.
func IsRegistered(name string) (bool, error) {
	name16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	if err := isRegistered.Find(); err != nil {
		return false, fmt.Errorf("load WSL API: %w", err)
	}
	registered, _, _ := isRegistered.Call(uintptr(unsafe.Pointer(name16)))
	runtime.KeepAlive(name16)
	return registered != 0, nil
}

// Distributions returns the registered names from the per-user WSL registry.
func Distributions() ([]string, error) {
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

// StartService runs the guest control protocol without inheriting the Windows cwd.
func StartService(distro, command string, stderr io.Writer) (*Command, error) {
	process, err := start(distro, command, false)
	if err != nil {
		return nil, err
	}
	go func() { _, _ = io.Copy(stderr, process.stderr) }()
	return process, nil
}

func (c *Command) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *Command) Write(p []byte) (int, error) { return c.stdin.Write(p) }
func (c *Command) CloseAndWait() error         { return c.Close() }
func (c *Command) Wait() error                 { _, err := c.wait(); return err }

// Command owns the redirected pipes and process handle.
type Command struct {
	stdin   *os.File
	stdout  *os.File
	stderr  *os.File
	handle  windows.Handle
	mu      sync.Mutex
	once    sync.Once
	code    uint32
	waitErr error
}

func start(name, command string, useCurrentDirectory bool) (*Command, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	process, err := launchProcess(name, command, useCurrentDirectory, windows.Handle(inR.Fd()), windows.Handle(outW.Fd()), windows.Handle(errW.Fd()))
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return nil, err
	}
	_ = inR.Close()
	_ = outW.Close()
	_ = errW.Close()
	return &Command{stdin: inW, stdout: outR, stderr: errR, handle: process}, nil
}

func (c *Command) kill() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handle == 0 {
		return nil
	}
	return windows.TerminateProcess(c.handle, 1)
}

func (c *Command) wait() (uint32, error) {
	c.once.Do(func() {
		_, c.waitErr = windows.WaitForSingleObject(c.handle, windows.INFINITE)
		if c.waitErr == nil {
			c.waitErr = windows.GetExitCodeProcess(c.handle, &c.code)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		_ = windows.CloseHandle(c.handle)
		c.handle = 0
	})
	return c.code, c.waitErr
}

func (c *Command) Close() error {
	_ = c.kill()
	err := c.Wait()
	_ = c.stdin.Close()
	_ = c.stdout.Close()
	_ = c.stderr.Close()
	return err
}

// launchProcess starts command in a registered distribution using the provided Windows handles.
// The returned process handle belongs to the caller.
func launchProcess(name, command string, useCurrentDirectory bool, stdin, stdout, stderr windows.Handle) (windows.Handle, error) {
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
	if err := launch.Find(); err != nil {
		return 0, fmt.Errorf("load WSL API: %w", err)
	}
	var process windows.Handle
	current := uintptr(0)
	if useCurrentDirectory {
		current = 1
	}
	hresult, _, _ := launch.Call(uintptr(unsafe.Pointer(name16)), uintptr(unsafe.Pointer(command16)), current,
		uintptr(stdin), uintptr(stdout), uintptr(stderr), uintptr(unsafe.Pointer(&process)))
	runtime.KeepAlive(name16)
	runtime.KeepAlive(command16)
	runtime.KeepAlive(&process)
	if failedHRESULT(hresult) {
		return 0, hresultError("WslLaunch", hresult)
	}
	return process, nil
}

// Run executes a non-interactive command and bridges its streams through pipes.
func Run(ctx context.Context, name, command string, stdin io.Reader, stdout, stderr io.Writer) (uint32, error) {
	process, err := start(name, command, true)
	if err != nil {
		return 0, err
	}
	defer process.Close()

	var copies sync.WaitGroup
	copyStream := func(dst io.Writer, src *os.File) {
		defer copies.Done()
		_, _ = io.Copy(dst, src)
		_ = src.Close()
	}
	copies.Add(2)
	go copyStream(stdout, process.stdout)
	go copyStream(stderr, process.stderr)
	inputDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(process.stdin, stdin)
		_ = process.stdin.Close()
		close(inputDone)
	}()
	stop := context.AfterFunc(ctx, func() { _ = process.kill() })
	defer stop()
	code, waitErr := process.wait()
	if waitErr != nil {
		return 0, waitErr
	}
	<-inputDone
	copies.Wait()
	if err := ctx.Err(); err != nil {
		return code, err
	}
	return code, nil
}

// UNCPath resolves a distribution path to its Windows WSL share path.
func UNCPath(ctx context.Context, distro, remote string) (string, error) {
	if remote == "" {
		remote = "/"
	}
	if remote == "~" || strings.HasPrefix(remote, "~/") {
		var home bytes.Buffer
		command := `sh -lc 'printf %s "$HOME"'`
		code, err := Run(ctx, distro, command, strings.NewReader(""), &home, io.Discard)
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

func ipv4Address(ctx context.Context, distro string, config configuration) (string, error) {
	if config.Version != 2 {
		return "", fmt.Errorf("WSL distribution %q uses WSL %d; NAT IP routing requires WSL 2", distro, config.Version)
	}
	mode, err := networkingMode()
	if err != nil {
		return "", err
	}
	if mode != "nat" {
		return "", fmt.Errorf("WSL distribution %q requires NAT networking; current mode is %q", distro, mode)
	}
	var output, diagnostics bytes.Buffer
	code, err := Run(ctx, distro, "ip -4 -o addr show scope global", strings.NewReader(""), &output, &diagnostics)
	if err != nil {
		return "", fmt.Errorf("query WSL IPv4 address: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("query WSL IPv4 address: %s", strings.TrimSpace(diagnostics.String()))
	}
	scanner := bufio.NewScanner(&output)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 || fields[1] == "lo" {
			continue
		}
		for i, field := range fields {
			if field != "inet" || i+1 >= len(fields) {
				continue
			}
			prefix, parseErr := netip.ParsePrefix(fields[i+1])
			if parseErr != nil {
				continue
			}
			address := prefix.Addr()
			if address.Is4() && address.IsGlobalUnicast() && !address.IsLoopback() && !address.IsLinkLocalUnicast() {
				return address.String(), nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("WSL distribution %q has no usable IPv4 address in NAT mode", distro)
}

// TargetAddress returns the distribution's default user and NAT IPv4 address
// in the same user@host form used for SSH destinations. When the address is
// unavailable, it keeps the distribution name as the host component.
func TargetAddress(ctx context.Context, distro string) string {
	config, err := getDistribution(distro)
	if err != nil {
		return distro
	}
	user := fmt.Sprint(config.DefaultUID)
	var stdout, stderr bytes.Buffer
	if code, runErr := Run(ctx, distro, "getent passwd "+user, strings.NewReader(""), &stdout, &stderr); runErr == nil && code == 0 {
		if entry, _, ok := strings.Cut(strings.TrimSpace(stdout.String()), ":"); ok && entry != "" {
			user = entry
		}
	}
	address, err := ipv4Address(ctx, distro, config)
	if err != nil || address == "" {
		address = distro
	}
	return user + "@" + address
}

func networkingMode() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find .wslconfig: %w", err)
	}
	file, err := os.Open(filepath.Join(home, ".wslconfig"))
	if os.IsNotExist(err) {
		return "nat", nil
	}
	if err != nil {
		return "", fmt.Errorf("read .wslconfig: %w", err)
	}
	defer file.Close()

	mode, inWSL2 := "nat", false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inWSL2 = strings.EqualFold(strings.TrimSpace(line[1:len(line)-1]), "wsl2")
			continue
		}
		if !inWSL2 {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "networkingMode") {
			mode = strings.ToLower(strings.TrimSpace(strings.SplitN(value, "#", 2)[0]))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read .wslconfig: %w", err)
	}
	return mode, nil
}

func failedHRESULT(value uintptr) bool { return uint32(value)&0x80000000 != 0 }

func hresultError(operation string, value uintptr) error {
	return fmt.Errorf("%s failed with HRESULT 0x%08x", operation, uint32(value))
}
