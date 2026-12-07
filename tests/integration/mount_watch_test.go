//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	sftpbind "github.com/jay-waves/sshore/internal/files/sftp"
	sftp "github.com/pkg/sftp/v2"
	"github.com/pkg/sftp/v2/localfs"
)

func TestMountDirectoryWatch(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		mountAgent, subscribe, compress bool
	}{
		{"plain mount pushes changes between file replies", true, true, false},
		{"compressed mount pushes changes between file replies", true, true, true},
		{"ordinary client keeps using file operations", true, false, false},
		{"server without watches keeps serving files", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := mountTestRemotePath(root)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			local, peer := net.Pipe()
			deadline, _ := ctx.Deadline()
			local.SetDeadline(deadline)
			peer.SetDeadline(deadline)
			done := make(chan error, 1)
			go func() {
				if tc.mountAgent {
					done <- sftpbind.Serve(peer, "1.0.0", false, "fixture", dir, nil, nil)
					return
				}
				server := sftp.Server{Handler: &localfs.ServerHandler{}, Debug: io.Discard, MaxDataLength: files.SFTPDataLength}
				done <- server.Serve(peer)
			}()
			defer func() {
				local.Close()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("server exit: %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Error("agent did not exit after disconnect")
				}
			}()

			var stream io.ReadWriteCloser = local
			var err error
			if tc.mountAgent {
				stream, _, err = sftpbind.OpenData(local, "1.0.0", false, nil, nil, tc.compress)
				if err != nil {
					t.Fatal(err)
				}
			}
			var opts []sftp.ClientOption
			events := make(chan string, 8)
			if tc.subscribe {
				opts = append(opts, sftp.WithDirectoryChanges(func(dir string) {
					select {
					case events <- dir:
					case <-ctx.Done():
					}
				}))
			}
			client, err := sftpbind.OpenClient(ctx, stream, 3*time.Second, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			enabled := tc.mountAgent && tc.subscribe
			if client.SupportsDirectoryWatch() != enabled {
				t.Fatal("unexpected watch negotiation")
			}
			if err := client.WatchDirectory(ctx, dir, ""); (err == nil) != enabled {
				t.Fatalf("subscribe: %v", err)
			}

			want := bytes.Repeat([]byte("file contents"), 16000)
			if err := os.WriteFile(filepath.Join(root, "item"), want, 0600); err != nil {
				t.Fatal(err)
			}
			if enabled {
				// No request is outstanding: the OS change must arrive on its own.
				select {
				case got := <-events:
					if got != dir {
						t.Fatalf("dirty directory %q, want %q", got, dir)
					}
				case <-ctx.Done():
					t.Fatal("no directory change")
				}
				if err := client.WatchDirectory(ctx, dir+"/missing", ""); err == nil {
					t.Fatal("missing directory accepted")
				}
			}
			// A rejected or unavailable watch leaves this same data stream usable.
			// ReadFile pipelines requests. Even on this unbuffered carrier, waiting
			// to send the next request must let older replies finish.
			got, err := client.ReadFile(dir + "/item")
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("read %d bytes: %v", len(got), err)
			}

			if enabled {
				if err := os.Remove(filepath.Join(root, "item")); err != nil {
					t.Fatal(err)
				}
				for {
					select {
					case change := <-events:
						if change == "" {
							return
						}
					case <-ctx.Done():
						t.Fatal("removal did not invalidate the cached tree")
					}
				}
			}
		})
	}
}
