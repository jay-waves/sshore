package sys

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
)

// DaemonTaskCgroup obtains a cgroup subtree for the account daemon.
func DaemonTaskCgroup() (string, error) {
	group, err := delegatedCgroup()
	if err == nil {
		return group, nil
	}
	if scopeErr := delegateDaemonScope(); scopeErr != nil {
		return "", fmt.Errorf("Linux shells require a delegated cgroup v2 subtree: %w", errors.Join(err, scopeErr))
	}
	group, err = delegatedCgroup()
	if err != nil {
		return "", fmt.Errorf("systemd daemon scope has no writable cgroup v2 subtree: %w", err)
	}
	return group, nil
}

// Move only this new daemon process, before it publishes its listener.
func delegateDaemonScope() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := dbus.SessionBusPrivateNoAutoStartup(dbus.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("connect to user bus: %w", err)
	}
	defer conn.Close()
	if err := conn.Auth(nil); err != nil {
		return err
	}
	if err := conn.Hello(); err != nil {
		return err
	}

	const service = "org.freedesktop.systemd1"
	const manager = service + ".Manager"
	name := "ssho-" + rand.Text() + ".scope"
	// A fast job can finish before StartTransientUnit returns its path.
	signals := make(chan *dbus.Signal, 1)
	conn.Signal(signals)
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchSender(service),
		dbus.WithMatchInterface(manager), dbus.WithMatchMember("JobRemoved"),
		dbus.WithMatchArg(2, name)); err != nil {
		return fmt.Errorf("watch systemd scope job: %w", err)
	}

	type property struct {
		Name  string
		Value dbus.Variant
	}
	properties := []property{
		{"Description", dbus.MakeVariant("ssho account daemon")},
		{"PIDs", dbus.MakeVariant([]uint32{uint32(os.Getpid())})},
		{"Delegate", dbus.MakeVariant(true)},
	}
	var auxiliary []struct {
		Name       string
		Properties []property
	}
	var job dbus.ObjectPath
	obj := conn.Object(service, "/org/freedesktop/systemd1")
	if err := obj.CallWithContext(ctx, manager+".StartTransientUnit", 0,
		name, "fail", properties, auxiliary).Store(&job); err != nil {
		return fmt.Errorf("start delegated systemd user scope: %w", err)
	}
	for {
		select {
		case signal, ok := <-signals:
			if !ok {
				return fmt.Errorf("systemd user bus closed before scope job completed")
			}
			if signal.Name != manager+".JobRemoved" || len(signal.Body) != 4 || signal.Body[1] != job {
				continue
			}
			if status := signal.Body[3]; status != "done" {
				return fmt.Errorf("start delegated systemd user scope: job %v", status)
			}
			return nil
		case <-ctx.Done():
			return fmt.Errorf("start delegated systemd user scope: %w", ctx.Err())
		}
	}
}
