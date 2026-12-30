package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
)

// Resource describes a mount or tunnel owned by the account daemon.
type Resource struct {
	Peer                                   bool   `json:",omitempty"`
	UID                                    TaskID `json:",omitzero"`
	Kind, Detail, Host, Remote, Mountpoint string
	HostIP                                 string `json:"host_ip,omitempty"`
	PeerHostname                           string `json:",omitempty"`
	RemoteHome                             string `json:"remote_home,omitempty"`
	WindowsPaths                           bool   `json:"windows_paths,omitempty"`
	ReadOnly                               bool
	ExposeMountPaths                       bool   `json:",omitempty"`
	Direction                              string `json:",omitempty"`
}

type resourceStartup struct {
	Type string `json:"type"`
	Resource
	Prompt string `json:"prompt,omitempty"`
	Error  string `json:"error,omitempty"`
}

type resourceStartupReply struct {
	Type   string `json:"type"`
	Secret []byte `json:"secret,omitempty"`
	Error  string `json:"error,omitempty"`
}

type resourceConfig struct {
	Directory string
	Env       []string
	Mount     *mountOptions
	Tunnel    *tunConfig
}

func (c resourceConfig) resource() Resource {
	switch {
	case c.Mount != nil && c.Tunnel == nil:
		m := c.Mount
		direction := "<-"
		if m.LocalSource != "" {
			direction = "->"
		}
		return Resource{Kind: "mount", Host: m.Host, ReadOnly: m.ReadOnly, Direction: direction, ExposeMountPaths: m.ExposeMountPaths}
	case c.Tunnel != nil && c.Mount == nil:
		n := c.Tunnel
		return Resource{Kind: "tunnel", Host: n.Host, Direction: "->", Remote: n.Target.String(), Detail: n.Target.String() + ":" + n.Protocol}
	default:
		return Resource{}
	}
}

func resourceToken() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func printStoppedResource(kind, name string) {
	switch kind {
	case "mount":
		logutil.New(os.Stdout).Info(fmt.Sprintf("Unmounted mount/%s.", name))
	case "tunnel":
		logutil.New(os.Stdout).Info(fmt.Sprintf("Disconnected tunnel/%s.", name))
	}
}

func launchMount(ctx context.Context, mount mountOptions) (Resource, error) {
	return launchResourceBackground(ctx, resourceConfig{Mount: &mount}, mount.SSHDirectory)
}

func launchResourceBackground(ctx context.Context, config resourceConfig, directory string) (Resource, error) {
	var e error
	if directory == "" {
		directory, e = os.Getwd()
		if e != nil {
			return Resource{}, e
		}
	}
	record, err := ensureLocalDaemonContext(ctx)
	if err != nil {
		return Resource{}, err
	}
	config.Directory, config.Env = directory, os.Environ()
	c, err := dialDaemonStream(ctx, record.DaemonEndpoint, time.Now().Add(5*time.Second), dataLaunch, config)
	if err != nil {
		return Resource{}, err
	}
	_ = c.SetDeadline(time.Time{})
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	enc, dec := jsontext.NewEncoder(c), jsontext.NewDecoder(c)
	// A lost daemon cancels an outstanding terminal prompt.
	promptCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	messages := make(chan resourceStartup)
	go func() {
		defer close(messages)
		for {
			var msg resourceStartup
			if err := json.UnmarshalDecode(dec, &msg); err != nil {
				cancel(err)
				return
			}
			if msg.Type == "error" {
				cancel(errors.New(msg.Error))
				return
			}
			select {
			case messages <- msg:
			case <-promptCtx.Done():
				return
			}
			if msg.Type == "started" {
				return
			}
		}
	}()
	for msg := range messages {
		switch msg.Type {
		case "prompt":
			secret, promptErr := promptSSHSecret(promptCtx, msg.Prompt)
			reply := resourceStartupReply{Type: "prompt-reply", Secret: secret}
			if promptErr != nil {
				if cause := context.Cause(promptCtx); cause != nil {
					clear(secret)
					return Resource{}, cause
				}
				reply.Error = promptErr.Error()
			}
			err := json.MarshalEncode(enc, reply)
			clear(secret)
			if promptErr != nil {
				return Resource{}, promptErr
			}
			if err != nil {
				return Resource{}, err
			}
		case "ready":
			if err := json.MarshalEncode(enc, resourceStartupReply{Type: "commit"}); err != nil {
				return Resource{}, err
			}
		case "started":
			if msg.UID == 0 {
				return Resource{}, fmt.Errorf("resource startup not acknowledged")
			}
			return msg.Resource, nil
		default:
			return Resource{}, fmt.Errorf("invalid resource startup message")
		}
	}
	return Resource{}, context.Cause(promptCtx)
}

func reportResourceStartup(record Resource) {
	detail := record.Detail
	if record.Kind == "mount" {
		mode := "read-write"
		if record.ReadOnly {
			mode = "read-only"
		}
		if record.Direction == "->" {
			detail = fmt.Sprintf("%s -> %s:%s · %s", record.Remote, record.Host, record.Mountpoint, mode)
		} else {
			detail = fmt.Sprintf("%s:%s -> %s · %s", record.Host, record.Remote, record.Mountpoint, mode)
		}
	} else if record.Kind == "tunnel" {
		if record.Direction == "->" {
			detail = fmt.Sprintf("local:%s -> %s", record.Detail, record.Host)
		} else {
			detail = record.Host + ":" + record.Detail
		}
	}
	logutil.New(os.Stdout).Info(fmt.Sprintf("Started %s/%s: %s", record.Kind, record.UID, cleanText(detail)))
}

func (s *daemonTasks) withImportsLocked(source []string) []string {
	var additions []string
	var names []string
	imports := make(map[string]Resource)
	for _, registered := range s.entries {
		task, ok := registered.(*daemonResourceTask)
		if !ok {
			continue
		}
		task.mu.Lock()
		record := task.record
		task.mu.Unlock()
		if record.Host == "" {
			continue
		}
		name := strings.ToUpper(record.Host)
		name = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
				return r
			}
			return '_'
		}, name)
		if name == "" {
			continue
		}
		if name[0] >= '0' && name[0] <= '9' {
			name = "_" + name
		}
		if record.Kind == "tunnel" && record.HostIP != "" {
			if record.Direction == "->" {
				continue
			}
			if record.Remote != "" && record.Remote != "127.0.0.1" {
				name += "_" + strings.ReplaceAll(record.Remote, ".", "_")
			}
			key := name + "_IP"
			if slices.Contains(names, key) {
				continue
			}
			names = append(names, key)
			additions = append(additions, key+"="+record.HostIP)
			continue
		}
		if !record.ExposeMountPaths || record.Mountpoint == "" {
			continue
		}
		// Duplicate grants and home + root imports share one environment
		// entry. Prefer the explicit filesystem root regardless of map order.
		if _, exists := imports[name]; !exists || record.Remote == "/" {
			imports[name] = record
		}
	}
	for name, record := range imports {
		names = append(names, name, name+"_HOME")
		additions = append(additions, name+"="+record.Mountpoint)
		if strings.HasPrefix(record.RemoteHome, "/") {
			remote := remoteMountPath{root: record.Remote, windows: record.WindowsPaths}
			if relative, ok := remote.Rel(record.RemoteHome); ok {
				additions = append(additions, name+"_HOME="+remote.Local(record.Mountpoint, relative))
			}
		}
	}
	if len(names) == 0 {
		return source
	}
	env := make([]string, 0, len(source)+len(additions))
	for _, item := range source {
		key, _, _ := strings.Cut(item, "=")
		remove := false
		for _, name := range names {
			if strings.EqualFold(key, name) {
				remove = true
				break
			}
		}
		if !remove {
			env = append(env, item)
		}
	}
	return append(env, additions...)
}

// resourceClient is the initiating CLI. Only the daemon speaks its startup protocol.
type resourceClient struct {
	conn    net.Conn
	enc     *jsontext.Encoder
	replies chan resourceStartupReply
}

func newResourceClient(ctx context.Context, c net.Conn, cancel context.CancelFunc) *resourceClient {
	client := &resourceClient{conn: c, enc: jsontext.NewEncoder(c), replies: make(chan resourceStartupReply)}
	go func() {
		stop := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Now()) })
		defer stop()
		dec := jsontext.NewDecoder(c)
		for {
			var reply resourceStartupReply
			if err := json.UnmarshalDecode(dec, &reply); err != nil {
				cancel()
				return
			}
			select {
			case client.replies <- reply:
			case <-ctx.Done():
				clear(reply.Secret)
				return
			}
			if reply.Type == "commit" {
				return
			}
		}
	}()
	return client
}

func (client *resourceClient) write(value resourceStartup) error {
	return json.MarshalEncode(client.enc, value)
}

func (client *resourceClient) prompt(ctx context.Context, text string) ([]byte, error) {
	if len(text) > maxSSHPrompt {
		return nil, fmt.Errorf("invalid SSH prompt")
	}
	if err := client.write(resourceStartup{Type: "prompt", Prompt: text}); err != nil {
		return nil, err
	}
	select {
	case reply := <-client.replies:
		if reply.Type != "prompt-reply" {
			clear(reply.Secret)
			return nil, errors.New("invalid prompt reply")
		}
		if reply.Error != "" {
			clear(reply.Secret)
			return nil, fmt.Errorf("SSH prompt failed: %s", reply.Error)
		}
		if len(reply.Secret) > maxSSHResponse {
			clear(reply.Secret)
			return nil, fmt.Errorf("invalid SSH secret response")
		}
		return reply.Secret, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (client *resourceClient) awaitCommit(ctx context.Context, worker *runningWorker) error {
	const timeout = 10 * time.Second
	_ = client.conn.SetWriteDeadline(time.Now().Add(timeout))
	if err := client.write(resourceStartup{Type: "ready"}); err != nil {
		return err
	}
	select {
	case reply := <-client.replies:
		clear(reply.Secret)
		if reply.Type != "commit" {
			return errors.New("expected resource commit")
		}
	case <-worker.done:
		return worker.startupError()
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(timeout):
		return errors.New("resource startup acknowledgement timed out")
	}

	return nil
}
