package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"

	logutil "github.com/jay-waves/sshore/internal/log"
)

// ResourceRecord holds the identity owned by the account daemon. It is
// exported so Gob includes it when sending an embedded startup record.
type ResourceRecord struct {
	UID                                          TaskID `json:",omitzero"`
	Kind, Detail, Name, Host, Remote, Mountpoint string
	HostIP                                       string `json:"host_ip,omitempty"`
	PeerHostname                                 string `json:",omitempty"`
	RemoteHome                                   string `json:"remote_home,omitempty"`
	WindowsPaths                                 bool   `json:"windows_paths,omitempty"`
	ReadOnly                                     bool
	ExposeMountPaths                             bool   `json:",omitempty"`
	Direction                                    string `json:",omitempty"`
}

type resourceStartup struct {
	ResourceRecord
	Mount *mountStartup `json:",omitempty"`
	Error string        `json:"error,omitempty"`
}

type resourceConfig struct {
	UID       TaskID `json:",omitzero"`
	AccountID string `json:"account_id,omitempty"`
	Mount     *ftpOptions
	Tunnel    *tunConfig
	Auth      *sshAuthEndpoint `json:",omitempty"`
}

func (c resourceConfig) record() ResourceRecord {
	record := ResourceRecord{UID: c.UID, Kind: c.kind()}
	switch record.Kind {
	case "mount":
		m := c.Mount
		record.Name, record.Host, record.ReadOnly, record.Direction = m.Name, m.Host, m.ReadOnly, "<-"
		record.ExposeMountPaths = m.ExposeMountPaths
		if m.LocalSource != "" {
			record.Direction = "->"
		}
	case "tunnel":
		n := c.Tunnel
		record.Name, record.Host, record.Direction = n.Name, n.Host, "<-"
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

type resourceService struct {
	log       io.Writer
	directory string

	record    ResourceRecord
	accountID string
	auth      *sshAuthEndpoint
}

func (s *resourceService) observePeer(info hostInfo) {
	s.record.PeerHostname = cleanText(info.Hostname)
}

func resourceToken() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func (s *resourceService) logWriter() io.Writer {
	if s.log != nil {
		return s.log
	}
	return os.Stderr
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
		changes[i] = resourceMutation{Kind: view.Kind, Name: view.Name, ID: view.UID}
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
			failures = append(failures, fmt.Errorf("%s/%s: %s", change.Kind, change.displayName(), result.Error))
		} else if result.Retained {
			fmt.Fprintf(os.Stdout, "Disconnected %s/%s. Mountpoint retained.\n", change.Kind, change.displayName())
		} else {
			printStoppedResource(change.Kind, change.displayName())
		}
	}
	return errors.Join(failures...)
}

// Resource workers receive startup and control messages through the account daemon.
type resourceCommitReply struct {
	Started bool   `json:"started,omitzero"`
	Error   string `json:"error,omitempty"`
}

func commitResourceStartup(enc *jsontext.Encoder, dec *jsontext.Decoder) error {
	if err := json.MarshalEncode(enc, "commit"); err != nil {
		return err
	}
	var reply resourceCommitReply
	if err := json.UnmarshalDecode(dec, &reply); err != nil {
		return fmt.Errorf("resource startup was not acknowledged: %w", err)
	}
	if reply.Started {
		return nil
	}
	if reply.Error != "" {
		return fmt.Errorf("resource startup: %s", reply.Error)
	}
	return fmt.Errorf("invalid resource startup reply")
}

func launchMount(ctx context.Context, mount ftpOptions) (ResourceRecord, error) {
	var directory string
	if mount.SSHDirectory != "" {
		directory = mount.SSHDirectory
	}
	return launchResourceBackground(ctx, resourceConfig{Mount: &mount}, directory)
}

func launchResourceBackground(ctx context.Context, config resourceConfig, directory string) (ResourceRecord, error) {
	auth, stopAuth, e := startSSHAuthBroker()
	if e != nil {
		return ResourceRecord{}, e
	}
	defer stopAuth()
	if directory == "" {
		directory, e = os.Getwd()
		if e != nil {
			return ResourceRecord{}, e
		}
	}
	config.Auth = auth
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
	var startup resourceStartup
	if e = json.UnmarshalDecode(dec, &startup); e != nil {
		return ResourceRecord{}, fmt.Errorf("resource startup failed: %w", e)
	}
	if startup.Error != "" {
		return ResourceRecord{}, fmt.Errorf("%s", startup.Error)
	}
	if e = commitResourceStartup(enc, dec); e != nil {
		return ResourceRecord{}, e
	}
	return startup.ResourceRecord, nil
}

func reportResourceStartup(record ResourceRecord) {
	name := record.Name
	if name == "" {
		name = record.UID.String()
	}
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
	logutil.New(os.Stdout).Info(fmt.Sprintf("Started %s/%s: %s", record.Kind, name, cleanText(detail)))
}

func (s *resourceService) peerTask(detail string) peerRecord {
	return peerRecord{AccountID: s.accountID, UID: s.record.UID, ProtocolVersion: protocolVersion, Kind: s.record.Kind, Name: s.record.Name, Detail: cleanText(detail)}
}
