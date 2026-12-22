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

	logutil "github.com/jay-waves/sshore/internal/log"
)

// ResourceRecord holds the identity owned by the account daemon. It is
// exported so Gob includes it when sending an embedded startup record.
type ResourceRecord struct {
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
	ResourceRecord
	Prompt string `json:"prompt,omitempty"`
	Error  string `json:"error,omitempty"`
}

type resourceStartupReply struct {
	Type   string `json:"type"`
	Secret []byte `json:"secret,omitempty"`
	Error  string `json:"error,omitempty"`
}

type resourceConfig struct {
	UID       TaskID `json:",omitzero"`
	AccountID string `json:"account_id,omitempty"`
	Mount     *mountOptions
	Tunnel    *tunConfig
}

func (c resourceConfig) record() ResourceRecord {
	record := ResourceRecord{UID: c.UID, Kind: c.kind()}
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

func stopConfirmedResources(ctx context.Context, views []resourceView) error {
	if len(views) == 0 {
		return nil
	}
	changes := make([]resourceMutation, len(views))
	for i, view := range views {
		changes[i] = resourceMutation{Kind: view.Kind, ID: view.UID}
	}
	var reply resourceReply
	record, err := existingDaemonRecord()
	if err == nil {
		err = callDaemon(ctx, record.daemonEndpoint, "Resource.StopConfirmed", changes, &reply)
	}
	if err != nil {
		return err
	}
	if len(reply.Results) != len(changes) {
		return fmt.Errorf("invalid resource cancellation response")
	}
	var failures []error
	for i, result := range reply.Results {
		change := changes[i]
		if result.Error != "" {
			failures = append(failures, fmt.Errorf("%s/%s: %s", change.Kind, change.ID, result.Error))
		} else {
			printStoppedResource(change.Kind, change.ID.String())
		}
	}
	return errors.Join(failures...)
}

// Resource workers receive startup and control messages through the account daemon.
type resourceCommitReply struct {
	Started bool   `json:"started,omitzero"`
	Error   string `json:"error,omitempty"`
}

func commitResourceStartup(enc *jsontext.Encoder) error {
	if err := json.MarshalEncode(enc, resourceStartupReply{Type: "commit"}); err != nil {
		return err
	}
	return nil
}

func validateResourceCommit(reply resourceCommitReply) error {
	if reply.Started {
		return nil
	}
	if reply.Error != "" {
		return fmt.Errorf("resource startup: %s", reply.Error)
	}
	return fmt.Errorf("invalid resource startup reply")
}

func launchMount(ctx context.Context, mount mountOptions) (ResourceRecord, error) {
	var directory string
	if mount.SSHDirectory != "" {
		directory = mount.SSHDirectory
	}
	return launchResourceBackground(ctx, resourceConfig{Mount: &mount}, directory)
}

func launchResourceBackground(ctx context.Context, config resourceConfig, directory string) (ResourceRecord, error) {
	var e error
	if directory == "" {
		directory, e = os.Getwd()
		if e != nil {
			return ResourceRecord{}, e
		}
	}
	c, _, e := openLocalDaemonContext(ctx, localDaemonRequest{
		Directory: directory,
		Env:       os.Environ(), Resource: &config,
	})
	if e != nil {
		return ResourceRecord{}, e
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	enc, dec := jsontext.NewEncoder(c), jsontext.NewDecoder(c)
	type startupMessage struct {
		startup   resourceStartup
		commit    resourceCommitReply
		committed bool
		err       error
	}
	messages := make(chan startupMessage, 1)
	sendMessage := func(message startupMessage) bool {
		select {
		case messages <- message:
			return true
		case <-ctx.Done():
			return false
		}
	}
	go func() {
		for {
			var startup resourceStartup
			if err := json.UnmarshalDecode(dec, &startup); err != nil {
				sendMessage(startupMessage{err: err})
				return
			}
			if !sendMessage(startupMessage{startup: startup}) {
				return
			}
			if startup.Type == "error" {
				return
			}
			if startup.Type == "ready" {
				var reply resourceCommitReply
				if err := json.UnmarshalDecode(dec, &reply); err != nil {
					sendMessage(startupMessage{err: fmt.Errorf("resource startup was not acknowledged: %w", err)})
					return
				}
				sendMessage(startupMessage{commit: reply, committed: true})
				return
			}
		}
	}()
	for {
		var message startupMessage
		select {
		case message = <-messages:
			if message.err != nil {
				return ResourceRecord{}, fmt.Errorf("resource startup failed: %w", message.err)
			}
		case <-ctx.Done():
			return ResourceRecord{}, ctx.Err()
		}
		startup := message.startup
		if startup.Type == "error" || startup.Error != "" {
			return ResourceRecord{}, fmt.Errorf("%s", startup.Error)
		}
		switch startup.Type {
		case "prompt":
			promptCtx, cancelPrompt := context.WithCancel(ctx)
			type promptResult struct {
				secret []byte
				err    error
			}
			promptDone := make(chan promptResult, 1)
			go func() {
				secret, err := promptSSHSecret(promptCtx, startup.Prompt)
				promptDone <- promptResult{secret: secret, err: err}
			}()
			var result promptResult
			select {
			case result = <-promptDone:
			case incoming := <-messages:
				cancelPrompt()
				result = <-promptDone
				clear(result.secret)
				if incoming.err != nil {
					return ResourceRecord{}, fmt.Errorf("resource startup failed: %w", incoming.err)
				}
				if incoming.startup.Type == "error" {
					return ResourceRecord{}, fmt.Errorf("%s", incoming.startup.Error)
				}
				return ResourceRecord{}, fmt.Errorf("unexpected resource startup message during SSH prompt")
			case <-ctx.Done():
				cancelPrompt()
				result = <-promptDone
				clear(result.secret)
				return ResourceRecord{}, ctx.Err()
			}
			cancelPrompt()
			secret, promptErr := result.secret, result.err
			reply := resourceStartupReply{Type: "prompt-reply", Secret: secret}
			if promptErr != nil {
				reply.Error = promptErr.Error()
			}
			e = json.MarshalEncode(enc, reply)
			clear(secret)
			if e != nil {
				return ResourceRecord{}, e
			}
			if promptErr != nil {
				return ResourceRecord{}, promptErr
			}
		case "ready":
			if e = commitResourceStartup(enc); e != nil {
				return ResourceRecord{}, e
			}
			var committed startupMessage
			select {
			case committed = <-messages:
			case <-ctx.Done():
				return ResourceRecord{}, ctx.Err()
			}
			if committed.err != nil {
				return ResourceRecord{}, fmt.Errorf("resource startup was not acknowledged: %w", committed.err)
			}
			if !committed.committed {
				return ResourceRecord{}, fmt.Errorf("invalid resource startup acknowledgement")
			}
			if e = validateResourceCommit(committed.commit); e != nil {
				return ResourceRecord{}, e
			}
			return startup.ResourceRecord, nil
		default:
			return ResourceRecord{}, fmt.Errorf("invalid resource startup message")
		}
	}
}

func reportResourceStartup(record ResourceRecord) {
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
