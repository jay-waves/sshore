package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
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

type resourceHandoff func(Resource, *registeredMount, resourceStop) error

type resourceConfig struct {
	Directory string
	Env       []string
	UID       TaskID `json:",omitzero"`
	AccountID string `json:"account_id,omitempty"`
	Mount     *mountOptions
	Tunnel    *tunConfig
}

func (c resourceConfig) resource() Resource {
	record := Resource{UID: c.UID, Kind: c.kind()}
	switch record.Kind {
	case "mount":
		m := c.Mount
		record.Host, record.ReadOnly, record.Direction = m.Host, m.ReadOnly, "<-"
		record.ExposeMountPaths = m.ExposeMountPaths
		if m.LocalSource != "" {
			record.Direction = "->"
		}
	case "tunnel":
		n := c.Tunnel
		record.Host, record.Direction = n.Host, "<-"
		record.Remote = n.Target.String()
		record.Detail = n.Target.String() + ":" + n.Protocol
		if n.Reverse {
			record.Direction = "->"
		}
	}
	return record
}

func (c resourceConfig) kind() string {
	switch {
	case c.Mount != nil && c.Tunnel == nil:
		return "mount"
	case c.Tunnel != nil && c.Mount == nil:
		return "tunnel"
	default:
		return ""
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
