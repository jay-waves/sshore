package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestWorkerCommit(t *testing.T) {
	for _, test := range []string{"commit", "shared mount", "lost final reply", "reject", "disconnect", "stop", "exit", "exit with commit"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tasks := new(daemonTasks)
			task, err := tasks.registerResource(Resource{Kind: "mount", Host: "server"}, cancel)
			if err != nil {
				t.Fatal(err)
			}
			defer tasks.finishResource(task)
			record := task.record
			record.Mountpoint = "mounted"
			var mount *registeredMount
			if test == "shared mount" {
				mount = &registeredMount{owner: ctx}
			}
			stops := 0
			w := &runningWorker{done: make(chan struct{}), stop: func() error { stops++; return nil }}
			server, cli := net.Pipe()
			defer server.Close()
			defer cli.Close()
			cli.SetDeadline(time.Now().Add(3 * time.Second))
			client := newResourceClient(ctx, server, cancel)
			result := make(chan error, 1)
			go func() { result <- task.commit(ctx, client, w, &record, mount) }()
			dec := jsontext.NewDecoder(cli)
			var msg resourceStartup
			if err := json.UnmarshalDecode(dec, &msg); err != nil || msg.Type != "ready" {
				t.Fatalf("ready: %v %v", msg, err)
			}
			if task.mount != nil || task.record.Mountpoint != "" {
				t.Fatal("mount visible before commit")
			}
			switch test {
			case "disconnect":
				cli.Close()
			case "exit":
				close(w.done)
			case "stop":
				if err := task.requestStop(); err != nil {
					t.Fatal(err)
				}
			default:
				if test == "exit with commit" {
					close(w.done)
				}
				reply := resourceStartupReply{Type: "commit"}
				if test == "reject" {
					reply.Type = "prompt-reply"
				}
				if err := json.MarshalEncode(jsontext.NewEncoder(cli), reply); err != nil {
					t.Fatal(err)
				}
				if test == "lost final reply" {
					cli.Close()
				}
				if test == "commit" || test == "shared mount" {
					if err := json.UnmarshalDecode(dec, &msg); err != nil || msg.Type != "started" || msg.Resource != record {
						t.Fatalf("started: %v %v", msg, err)
					}
				}
			}
			err = <-result
			if test != "commit" && test != "lost final reply" && test != "shared mount" {
				if err == nil || task.mount != nil || task.record.Mountpoint != "" || stops != 0 {
					t.Fatalf("published failed startup: %v %+v", err, task.record)
				}
				return
			}
			if err != nil || task.mount != mount || task.record != record {
				t.Fatalf("commit: %v %+v", err, task.record)
			}
			for range 2 {
				if err := task.requestStop(); err != nil {
					t.Fatal(err)
				}
			}
			if mount != nil {
				if stops != 0 || ctx.Err() == nil {
					t.Fatal("stopped shared worker instead of grant")
				}
			} else if stops != 1 || ctx.Err() != nil {
				t.Fatalf("stops=%d context=%v", stops, ctx.Err())
			}
		})
	}
}

// Exercise real pipes including output larger than the pipe buffer at shutdown.
func TestNativeWorkerReap(t *testing.T) {
	if os.Getenv("SSHO_TEST_REAP_CHILD") == "1" {
		fmt.Println("READY 127.9.0.12")
		io.Copy(io.Discard, os.Stdin)
		fmt.Print(strings.Repeat("x", 1<<20))
		return
	}
	for _, rollback := range []bool{false, true} {
		ctx, abort := context.WithTimeout(t.Context(), 10*time.Second)
		defer abort()
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(child, exe, "-test.run=^TestNativeWorkerReap$")
		cmd.Env = append(os.Environ(), "SSHO_TEST_REAP_CHILD=1")
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		output, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(output)
		ip, err := readTunnelReady(reader)
		w := watchWorker(cmd, reader, cancel, input.Close)
		if err != nil || ip.String() != "127.9.0.12" {
			abort()
			w.wait()
			t.Fatalf("ready: %v %v", ip, err)
		}
		if rollback {
			abort()
		} else if err := w.stop(); err != nil {
			t.Fatal(err)
		}
		err = w.wait()
		if (err != nil) != rollback || cmd.ProcessState == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("rollback=%v wait=%v state=%v", rollback, err, cmd.ProcessState)
		}
	}
}

func TestTunnelReadiness(t *testing.T) {
	for _, line := range []string{"READY 127.9.0.0\n", "READY 127.9.255.255\n", "READY 127.0.0.1\n", "127.9.1.2\n", "READY 127.9.1.2"} {
		if _, err := readTunnelReady(bufio.NewReader(strings.NewReader(line))); err == nil {
			t.Fatalf("accepted %q", line)
		}
	}
}
