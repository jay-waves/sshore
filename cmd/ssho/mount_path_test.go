package main

import (
	"path/filepath"
	"slices"
	"testing"

	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func TestWindowsRootMountHome(t *testing.T) {
	point := t.TempDir()
	record := Resource{
		Kind: "mount", Host: "127.0.0.1", Remote: "/", RemoteHome: "/C:/Users/test",
		Mountpoint: point, WindowsPaths: true, ExposeMountPaths: true,
	}
	mount := newRegisteredMount(t.Context(), mountOptions{Host: record.Host}, "", sshio.Destination{User: "test"}, true)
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
