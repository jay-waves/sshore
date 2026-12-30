package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func TestMountReuse(t *testing.T) {
	dest := sshio.Destination{Host: "server", User: "user", Port: "22", IdentityFiles: []string{"key"}}
	opts := mountOptions{Host: "dev", Remote: "/a", ReadOnly: true}
	active := &mountVolume{owner: t.Context(), host: opts.Host, readOnly: true, destination: dest}
	active.destination.PeerIP = "127.0.0.1"
	tasks := daemonTasks{entries: map[TaskID]daemonTask{1: &daemonResourceTask{mount: active}}}
	opts.Remote = "/b"
	if tasks.findImport(opts, dest) != active {
		t.Fatal("compatible grant did not reuse volume")
	}
	for _, change := range []func(*mountOptions, *sshio.Destination){
		func(o *mountOptions, _ *sshio.Destination) { o.ReadOnly = false },
		func(o *mountOptions, _ *sshio.Destination) { o.NoReconnect = true },
		func(o *mountOptions, _ *sshio.Destination) { o.SSH = []string{"-4"} },
		func(_ *mountOptions, d *sshio.Destination) { d.User = "other" },
		func(_ *mountOptions, d *sshio.Destination) { d.IdentityFiles = []string{"other"} },
		func(_ *mountOptions, d *sshio.Destination) { d.HostKeyAlias = "other" },
	} {
		o, d := opts, dest
		change(&o, &d)
		if tasks.findImport(o, d) != nil {
			t.Fatalf("reused incompatible volume for %+v %+v", o, d)
		}
	}
}

func TestPendingImportCancellation(t *testing.T) {
	var tasks daemonTasks
	unlock, err := tasks.beginImport(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tasks.beginImport(ctx, "host"); !errors.Is(err, context.Canceled) {
		t.Fatalf("second launch bypassed pending import: %v", err)
	}
	unlock()
	next, err := tasks.beginImport(t.Context(), "host")
	if err != nil {
		t.Fatal(err)
	}
	next()
}

func TestWindowsRootMountHome(t *testing.T) {
	point := t.TempDir()
	record := Resource{
		Kind: "mount", Host: "127.0.0.1", Remote: "/", RemoteHome: "/C:/Users/test",
		Mountpoint: point, WindowsPaths: true, ExposeMountPaths: true,
	}
	mount := &mountVolume{owner: t.Context(), host: record.Host, destination: sshio.Destination{User: "test"}, windows: true}
	tasks := daemonTasks{entries: map[TaskID]daemonTask{1: &daemonResourceTask{record: record, mount: mount}}}
	home := filepath.Join(point, "c", "Users", "test")
	if env := tasks.withImportsLocked(nil); !slices.Contains(env, "_127_0_0_1_HOME="+home) {
		t.Fatalf("imports: %q", env)
	}
	launch, err := tasks.mountLaunch(filepath.Join(home, ".ssho"))
	if err != nil {
		t.Fatal(err)
	}
	remote := remoteMountPath{root: launch.Root, windows: launch.WindowsPaths}
	got, err := remote.Native(launch.Relative)
	if err != nil || got != "C:\\Users\\test\\.ssho" {
		t.Fatalf("mounted shell directory: %q, %v", got, err)
	}
}
