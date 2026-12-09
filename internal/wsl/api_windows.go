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
	api               = windows.NewLazySystemDLL("api-ms-win-wsl-api-l1-1-0.dll")
	isRegistered      = api.NewProc("WslIsDistributionRegistered")
	getConfiguration  = api.NewProc("WslGetDistributionConfiguration")
	launch            = api.NewProc("WslLaunch")
	launchInteractive = api.NewProc("WslLaunchInteractive")
	coTaskMemFree     = windows.NewLazySystemDLL("ole32.dll").NewProc("CoTaskMemFree")
)

// Configuration describes the settings returned by WslGetDistributionConfiguration.
type Configuration struct {
	Version                     uint32
	DefaultUID                  uint32
	Flags                       uint32
	DefaultEnvironmentVariables []string
}

// GetConfiguration queries a registered distribution through the native WSL API.
func GetConfiguration(name string) (Configuration, error) {
	var config Configuration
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
		uintptr(unsafe.Pointer(&config.Flags)),
		uintptr(unsafe.Pointer(&environmentArray)),
		uintptr(unsafe.Pointer(&environmentCount)),
	)
	runtime.KeepAlive(name16)
	if failedHRESULT(hresult) {
		return Configuration{}, hresultError("WslGetDistributionConfiguration", hresult)
	}
	if environmentArray != nil {
		defer coTaskMemFree.Call(uintptr(unsafe.Pointer(environmentArray)))
		if environmentCount > 0 {
			pointers := unsafe.Slice(environmentArray, int(environmentCount))
			config.DefaultEnvironmentVariables = make([]string, 0, environmentCount)
			for _, pointer := range pointers {
				if pointer != nil {
					config.DefaultEnvironmentVariables = append(config.DefaultEnvironmentVariables, windows.BytePtrToString(pointer))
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

// Command is one WslLaunch process. Stdout and Stdin stay open for the service protocol.
type Command struct {
	Stdin   *os.File
	Stdout  *os.File
	Stderr  *os.File
	handle  windows.Handle
	once    sync.Once
	code    uint32
	waitErr error
}

// Start runs command inside the distribution and returns its pipes.
func Start(name, command string) (*Command, error) {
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
	process, err := Launch(name, command, false, windows.Handle(inR.Fd()), windows.Handle(outW.Fd()), windows.Handle(errW.Fd()))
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
	return &Command{Stdin: inW, Stdout: outR, Stderr: errR, handle: process}, nil
}

func (c *Command) Kill() error {
	if c.handle == 0 {
		return nil
	}
	return windows.TerminateProcess(c.handle, 1)
}

func (c *Command) Wait() (uint32, error) {
	c.once.Do(func() {
		_, c.waitErr = windows.WaitForSingleObject(c.handle, windows.INFINITE)
		if c.waitErr == nil {
			c.waitErr = windows.GetExitCodeProcess(c.handle, &c.code)
		}
		_ = windows.CloseHandle(c.handle)
		c.handle = 0
	})
	return c.code, c.waitErr
}

func (c *Command) Close() error {
	_ = c.Kill()
	_, err := c.Wait()
	_ = c.Stdin.Close()
	_ = c.Stdout.Close()
	_ = c.Stderr.Close()
	return err
}

// Launch starts command in a registered distribution using the provided Windows handles.
// The returned process handle belongs to the caller.
func Launch(name, command string, useCurrentDirectory bool, stdin, stdout, stderr windows.Handle) (windows.Handle, error) {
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

// LaunchInteractive runs an interactive command against the caller's console.
func LaunchInteractive(name, command string, useCurrentDirectory bool) (uint32, error) {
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
	if err := launchInteractive.Find(); err != nil {
		return 0, fmt.Errorf("load WSL API: %w", err)
	}
	var exitCode uint32
	current := uintptr(0)
	if useCurrentDirectory {
		current = 1
	}
	hresult, _, _ := launchInteractive.Call(uintptr(unsafe.Pointer(name16)), uintptr(unsafe.Pointer(command16)), current,
		uintptr(unsafe.Pointer(&exitCode)))
	runtime.KeepAlive(name16)
	runtime.KeepAlive(command16)
	runtime.KeepAlive(&exitCode)
	if failedHRESULT(hresult) {
		return 0, hresultError("WslLaunchInteractive", hresult)
	}
	return exitCode, nil
}

// Run executes a non-interactive command and bridges its streams through pipes.
func Run(ctx context.Context, name, command string, stdin io.Reader, stdout, stderr io.Writer) (uint32, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer inR.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		inW.Close()
		return 0, err
	}
	defer outR.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		inW.Close()
		outW.Close()
		return 0, err
	}
	defer errR.Close()
	process, err := Launch(name, command, true, windows.Handle(inR.Fd()), windows.Handle(outW.Fd()), windows.Handle(errW.Fd()))
	if err != nil {
		inW.Close()
		outW.Close()
		errW.Close()
		return 0, err
	}
	_ = inR.Close()
	_ = outW.Close()
	_ = errW.Close()

	var copies sync.WaitGroup
	copyStream := func(dst io.Writer, src *os.File) {
		defer copies.Done()
		_, _ = io.Copy(dst, src)
		_ = src.Close()
	}
	copies.Add(2)
	go copyStream(stdout, outR)
	go copyStream(stderr, errR)
	inputDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(inW, stdin)
		_ = inW.Close()
		close(inputDone)
	}()
	cancelDone := make(chan struct{})
	cancelExited := make(chan struct{})
	go func() {
		defer close(cancelExited)
		select {
		case <-ctx.Done():
			_ = windows.TerminateProcess(process, 1)
		case <-cancelDone:
		}
	}()
	_, waitErr := windows.WaitForSingleObject(process, windows.INFINITE)
	close(cancelDone)
	<-cancelExited
	var code uint32
	if waitErr == nil {
		waitErr = windows.GetExitCodeProcess(process, &code)
	}
	_ = windows.CloseHandle(process)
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

// IPv4Address returns the first usable IPv4 address assigned to a NAT-mode
// distribution. WSL stores the networking mode globally in .wslconfig.
func IPv4Address(ctx context.Context, distro string) (string, error) {
	config, err := GetConfiguration(distro)
	if err != nil {
		return "", fmt.Errorf("read WSL distribution configuration: %w", err)
	}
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
	config, err := GetConfiguration(distro)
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
	address, err := IPv4Address(ctx, distro)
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
