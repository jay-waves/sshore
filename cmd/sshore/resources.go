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
	"strings"
	"sync"

	logutil "github.com/jay-waves/sshore/internal/log"
)

// The account daemon owns resource identity and controls each worker over pipes.
type resourceRecord struct {
	UID                                          TaskID `json:",omitzero"`
	PeerKey                                      string `json:",omitempty"`
	Kind, Detail, Name, Host, Remote, Mountpoint string
	HostIP                                       string `json:"host_ip,omitempty"`
	PeerHostname                                 string `json:",omitempty"`
	ReadOnly                                     bool
	Direction                                    string `json:",omitempty"`
}

type resourceStartup struct {
	resourceRecord
	Mount *mountStartup `json:",omitempty"`
	Error string        `json:"error,omitempty"`
}

type resourceConfig struct {
	UID     TaskID `json:",omitzero"`
	PeerKey string `json:",omitempty"`
	Mount   *ftpOptions
	Forward *forwardConfig
	Network *networkConfig
	Auth    *sshAuthEndpoint `json:",omitempty"`
}

func (c resourceConfig) record() resourceRecord {
	record := resourceRecord{UID: c.UID, PeerKey: c.PeerKey, Kind: c.kind()}
	switch record.Kind {
	case "mount":
		m := c.Mount
		record.Name, record.Host, record.ReadOnly, record.Direction = m.Name, m.Host, m.ReadOnly, "<-"
		if m.LocalSource != "" {
			record.Direction = "->"
		}
	case "forward":
		f := c.Forward
		record.Name, record.Host, record.Direction = f.Name, f.Host, f.direction()
	case "network":
		n := c.Network
		record.Name, record.Host, record.HostIP, record.Direction = n.Name, n.Host, n.IP, "<-"
	}
	return record
}

func (c resourceConfig) kind() string {
	switch {
	case c.Mount != nil && c.Forward == nil && c.Network == nil:
		return "mount"
	case c.Forward != nil && c.Mount == nil && c.Network == nil:
		return "forward"
	case c.Network != nil && c.Mount == nil && c.Forward == nil:
		return "network"
	default:
		return ""
	}
}

type resourceService struct {
	log       io.Writer
	directory string

	record      resourceRecord
	auth        *sshAuthEndpoint
	peerKeyOnce sync.Once
	peerKey     string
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
	case "forward":
		logutil.New(os.Stdout).Info(fmt.Sprintf("Closed forward/%s.", name))
	case "network":
		logutil.New(os.Stdout).Info(fmt.Sprintf("Disconnected network/%s.", name))
	}
}

func stopConfirmedResources(ctx context.Context, views []resourceView) error {
	if len(views) == 0 {
		return nil
	}
	changes := make([]resourceMutation, len(views))
	for i, view := range views {
		kind, name, _ := strings.Cut(view.ID, "/")
		changes[i] = resourceMutation{Kind: kind, Ref: name, ID: view.UID}
	}
	reply, err := daemonResourceRequest(ctx, "/resources/stop-confirmed", changes)
	if err != nil {
		return err
	}
	if len(reply.Failures) != len(changes) || len(reply.Retained) != 0 && len(reply.Retained) != len(changes) {
		return fmt.Errorf("invalid resource cancellation response")
	}
	var failures []error
	for i, failure := range reply.Failures {
		change := changes[i]
		if failure != "" {
			failures = append(failures, fmt.Errorf("%s/%s: %s", change.Kind, change.Ref, failure))
		} else if len(reply.Retained) != 0 && reply.Retained[i] {
			fmt.Fprintf(os.Stdout, "Disconnected %s/%s. Mountpoint retained.\n", change.Kind, change.Ref)
		} else {
			printStoppedResource(change.Kind, change.Ref)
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

// Start every approved mapping even if a different local bind fails.
func startResources(ctx context.Context, configs []resourceConfig, started func(resourceRecord)) error {
	var failures []error
	for _, config := range configs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		var connection *recentConnection
		if config.Mount != nil {
			connection = config.Mount.Connection
		} else if config.Forward != nil {
			connection = config.Forward.Connection
		}
		var directory, local string
		if connection != nil {
			directory, local = connection.Directory, originHostKey
		}
		record, err := launchResourceBackground(ctx, config, directory)
		if err == nil {
			started(record)
			continue
		}
		if f := config.Forward; f != nil {
			err = fmt.Errorf("%s: %w", f.description(local, f.Host), err)
		} else if n := config.Network; n != nil {
			err = fmt.Errorf("network %s: %w", n.Host, err)
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func launchResourceBackground(ctx context.Context, config resourceConfig, directory string) (resourceRecord, error) {
	auth, stopAuth, e := startSSHAuthBroker()
	if e != nil {
		return resourceRecord{}, e
	}
	defer stopAuth()
	if directory == "" {
		directory, e = os.Getwd()
		if e != nil {
			return resourceRecord{}, e
		}
	}
	config.Auth = auth
	c, _, e := openLocalDaemonContext(ctx, localDaemonRequest{
		Kind: "resource", Directory: directory,
		Env: os.Environ(), Resource: &config,
	})
	if e != nil {
		return resourceRecord{}, e
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	enc, dec := jsontext.NewEncoder(c), jsontext.NewDecoder(c)
	var startup resourceStartup
	if e = json.UnmarshalDecode(dec, &startup); e != nil {
		return resourceRecord{}, fmt.Errorf("resource startup failed: %w", e)
	}
	if startup.Error != "" {
		return resourceRecord{}, fmt.Errorf("%s", startup.Error)
	}
	if e = commitResourceStartup(enc, dec); e != nil {
		return resourceRecord{}, e
	}
	return startup.resourceRecord, nil
}

func reportResourceStartup(record resourceRecord) {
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
	}
	logutil.New(os.Stdout).Info(fmt.Sprintf("Started %s/%s: %s", record.Kind, record.Name, cleanText(detail)))
}

func (s *resourceService) peerTask(detail string) peerRecord {
	s.peerKeyOnce.Do(func() {
		s.peerKey = s.record.PeerKey
		if s.peerKey == "" {
			s.peerKey = newOpaqueUID()
		}
	})
	return peerRecord{Direction: s.record.Direction, UID: s.record.UID, Version: version, Key: s.peerKey, ID: s.record.Kind + "/" + s.record.Name, Manager: taskManagerLabel(), Detail: cleanText(detail)}
}
