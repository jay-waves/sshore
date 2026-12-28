package main

import (
	"reflect"
	"testing"

	"github.com/jay-waves/sshore/internal/workerargs"
)

func TestWorkerArgDeclarations(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want []string
	}{
		{
			name: "mount export",
			in: mountWorkerArgs{
				Root: "C:/data", ExcludeMountTree: true, Managed: true,
				ReadOnly: true, NoReconnect: true,
			},
			want: []string{
				"--root", "C:/data", "--exclude-mount-tree", "--managed", "--read-only", "--no-reconnect",
			},
		},
		{
			name: "mount",
			in:   mountWorkerArgs{RemoteRoot: "/srv/data", Managed: true},
			want: []string{"--remote-root", "/srv/data", "--managed"},
		},
		{
			name: "tunnel forward",
			in:   tunnelWorkerArgs{TargetHost: "127.0.0.1", Protocol: "tcp", Resource: "resource-key"},
			want: []string{"--target-host", "127.0.0.1", "--protocol", "tcp", "--resource", "resource-key"},
		},
		{
			name: "tunnel capture",
			in:   captureWorkerArgs{WSL: "Ubuntu", LocalPort: "0"},
			want: []string{
				"--wsl", "Ubuntu", "--local-port", "0",
			},
		},
		{
			name: "plain pty wsl",
			in:   plainWSLWorkerArgs{Distribution: "Ubuntu", Command: []string{"echo", "hello world"}},
			want: []string{"--plain-wsl", "Ubuntu", "--", "echo", "hello world"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := workerargs.Encode(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Encode() = %#v, want %#v", got, tt.want)
			}
		})
	}
}
