//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/jay-waves/sshore/tests/internal/mountfixture"
	sftp "github.com/pkg/sftp/v2"
	"github.com/pkg/sftp/v2/localfs"
)

func TestMountDirectoryWatch(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		native, subscribe, compress bool
	}{
		{"plain mount pushes changes between file replies", true, true, false},
		{"compressed mount pushes changes between file replies", true, true, true},
		{"ordinary client keeps using file operations", true, false, false},
		{"server without watches keeps serving files", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := mountTestRemotePath(root)
			worker := os.Getenv("SSHO_FS_SERVER")
			if tc.native {
				if worker == "" {
					t.Skip("set SSHO_FS_SERVER to the ssho-export executable")
				}
				dir = "/"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			local, peer := net.Pipe()
			deadline, _ := ctx.Deadline()
			local.SetDeadline(deadline)
			peer.SetDeadline(deadline)
			done := make(chan error, 1)
			go func() {
				if tc.native {
					done <- mnt.ServeNative(ctx, worker, root, mnt.SFTPStream(peer, tc.compress))
					return
				}
				server := sftp.Server{Handler: &localfs.ServerHandler{}, Debug: io.Discard, MaxDataLength: mnt.SFTPDataLength}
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

			stream := mnt.NewSFTPWire(mnt.SFTPStream(local, tc.compress), false)
			opts := []sftp.ClientOption{sftp.WithMaxDataLength(mnt.SFTPDataLength)}
			events := make(chan string, 8)
			if tc.subscribe {
				opts = append(opts, sftp.WithDirectoryChanges(func(dir string) {
					select {
					case events <- dir:
					case <-ctx.Done():
					}
				}))
			}
			client, err := sftp.NewClientPipe(ctx, stream, stream, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			enabled := tc.native && tc.subscribe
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
				if err := client.WatchDirectory(ctx, "/missing", ""); err == nil {
					t.Fatal("missing directory accepted")
				}
			}
			// A rejected or unavailable watch leaves this same data stream usable.
			// ReadFile pipelines requests. Even on this unbuffered carrier, waiting
			// to send the next request must let older replies finish.
			got, err := client.ReadFile(path.Join(dir, "item"))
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
