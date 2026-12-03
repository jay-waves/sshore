package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	deployment "github.com/jay-waves/sshore/internal/release/remote"
	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

// The account daemon owns resource identity and controls each worker over pipes.
type resourceRecord struct {
	UID                                          string `json:",omitempty"`
	Kind, Detail, Name, Host, Remote, Mountpoint string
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
	UID     string `json:",omitempty"`
	Mount   *ftpOptions
	Forward *forwardConfig
	Auth    *sshAuthEndpoint `json:",omitempty"`
}

func (c resourceConfig) record() resourceRecord {
	record := resourceRecord{UID: c.UID, Kind: c.kind()}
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
	}
	return record
}

func (c resourceConfig) kind() string {
	switch {
	case c.Mount != nil && c.Forward == nil:
		return "mount"
	case c.Forward != nil && c.Mount == nil:
		return "forward"
	default:
		return ""
	}
}

type resourceService struct {
	log       io.Writer
	directory string

	record resourceRecord
	auth   *sshAuthEndpoint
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
		consoleLog(os.Stdout).Info().Msgf("Unmounted mount/%s.", name)
	case "forward":
		consoleLog(os.Stdout).Info().Msgf("Closed forward/%s.", name)
	}
}

func stopConfirmedResources(ctx context.Context, views []resourceView) error {
	if len(views) == 0 {
		return nil
	}
	changes := make([]resourceMutation, len(views))
	for i, view := range views {
		kind, name, _ := strings.Cut(view.ID, "/")
		changes[i] = resourceMutation{Kind: kind, Ref: name, Identity: view.Identity}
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

func runKillAll(o options, reset bool) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	if o.host == "" {
		err = killLocalAccount(ctx, reset)
	} else {
		err = killRemoteAccount(ctx, o, reset)
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func killLocalAccount(ctx context.Context, reset bool) error {
	var startup *sys.FileLock
	if reset {
		if err := requireLocalMaintenance("kill --all --reset"); err != nil {
			return err
		}
		var err error
		startup, err = daemonFileLock("startup")
		if err != nil {
			return err
		}
		defer startup.Close()
	}
	snapshot, err := readDaemonSnapshot(ctx)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := confirmDaemonShutdown("", snapshot, nil, reset); err != nil {
		return err
	}
	var paths resetPaths
	if reset {
		paths, err = prepareReset()
		if err != nil {
			return err
		}
	}
	if snapshot.Instance != "" {
		if err := requestDaemonShutdown(snapshot); err != nil {
			return err
		}
	}
	if reset {
		owner, err := daemonFileLock("owner")
		if err != nil {
			return err
		}
		defer owner.Close()
		if err := paths.clear(startup, owner); err != nil {
			return err
		}
		auditAction("account_state_reset", "kill")
		fmt.Println("Local sshore state and caches cleared.")
	} else if snapshot.Instance == "" {
		fmt.Println("No account daemon is running.")
	} else {
		auditAction("daemon_stopped", "kill")
		fmt.Println("Tasks ended; daemon stopped.")
	}
	return nil
}

func killRemoteAccount(ctx context.Context, o options, reset bool) error {
	var local []resourceView
	record, err := existingDaemonRecord()
	if err == nil {
		err = daemonJSON(ctx, record, "/resources/for-host", o.host, &local)
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	request := remoteServiceRequest{Operation: "daemon-admin"}
	if reset {
		request.Mode = "reset"
	}
	connection := remoteService(sshConnectionOptions(o), request)
	connection = withSSHDiagnostics(connection, os.Stderr, nil)
	client, err := transportio.Dial(ctx, connection)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	process, err := connection.OpenCommand(ctx, client, os.Stderr)
	if err != nil && !errors.Is(err, deployment.ErrMissing) {
		return err
	}
	var snapshot daemonSnapshot
	var decoder *jsontext.Decoder
	if process != nil {
		defer process.CloseAndWait()
		decoder = jsontext.NewDecoder(process)
		reply, err := readDaemonAdminReply(decoder)
		if err != nil {
			return err
		}
		snapshot = reply.Snapshot
	}
	if err := confirmDaemonShutdown(o.host, snapshot, local, reset); err != nil {
		return err
	}
	if process != nil && (snapshot.Instance != "" || reset) {
		if err := writeControlJSON(process, true); err != nil {
			return err
		}
		if _, err := readDaemonAdminReply(decoder); err != nil {
			return err
		}
		if err := process.Wait(); err != nil {
			return err
		}
	}
	if err := stopConfirmedResources(ctx, local); err != nil {
		return fmt.Errorf("local resource cleanup: %w", err)
	}
	if reset && process != nil {
		if err := removeRemoteServer(ctx, client); err != nil {
			return err
		}
		auditAction("account_state_reset", "kill")
		fmt.Println("Remote sshore server and data cleared.")
	} else if snapshot.Instance == "" {
		fmt.Println("No remote daemon is running.")
	} else {
		auditAction("daemon_stopped", "kill")
		fmt.Println("Tasks ended; daemon stopped.")
	}
	return nil
}

func readDaemonAdminReply(decoder *jsontext.Decoder) (daemonAdminReply, error) {
	var reply daemonAdminReply
	if err := json.UnmarshalDecode(decoder, &reply); err != nil {
		return reply, fmt.Errorf("remote daemon administration unavailable: %w", err)
	}
	if reply.Error != "" {
		return reply, fmt.Errorf("%s", reply.Error)
	}
	return reply, nil
}

func confirmDaemonShutdown(host string, snapshot daemonSnapshot, resources []resourceView, reset bool) error {
	if !reset && len(snapshot.Tasks)+len(resources) == 0 {
		return nil
	}
	local := host == ""
	if local {
		host = "local"
	}
	if len(snapshot.Tasks) > 0 {
		printDaemonSnapshot(os.Stdout, host, snapshot)
	}
	if len(resources) > 0 {
		writeList(os.Stdout, inventory{Resources: resources}, "", termui.ColorEnabled(os.Stdout))
	}
	question := "End the listed tasks and stop the daemon? [y/N]"
	if reset {
		question = "End tasks and clear local sshore state and caches? [y/N]"
		if !local {
			question = fmt.Sprintf("End tasks and delete this client's sshore %s server and state on %s? [y/N]", version, cleanText(host))
		}
	}
	prompt := termui.StatusLine(termui.ColorEnabled(os.Stderr), termui.Warning, question)
	fmt.Fprint(os.Stderr, prompt+" ")
	if !confirmKillAll(os.Stdin) {
		return fmt.Errorf("cancelled; no tasks ended")
	}
	return nil
}

func confirmKillAll(input io.Reader) bool {
	answer, err := bufio.NewReader(input).ReadString('\n')
	if err != nil {
		return false
	}
	return termui.ConfirmYes(answer) || strings.EqualFold(strings.TrimSpace(answer), "kill")
}

func printDaemonSnapshot(w *os.File, host string, snapshot daemonSnapshot) {
	fmt.Fprintf(w, "HOST  %s · daemon %s\n", cleanText(host), cleanText(snapshot.Version))
	table := [][]termui.TableCell{{{Text: "ID"}, {Text: "TYPE"}}}
	tasks := slices.Clone(snapshot.Tasks)
	for i := range tasks {
		tasks[i].ID = strings.TrimPrefix(tasks[i].ID, "task:")
	}
	for i, task := range tasks {
		width := min(6, len(task.ID))
		for _, neighbor := range []int{i - 1, i + 1} {
			if neighbor < 0 || neighbor >= len(tasks) {
				continue
			}
			for width < len(task.ID) && strings.HasPrefix(tasks[neighbor].ID, task.ID[:width]) {
				width++
			}
		}
		table = append(table, []termui.TableCell{{Text: taskDisplayID(task.ID[:width], task.Name, false)}, {Text: task.Kind}})
	}
	termui.WriteTable(w, table, 0, -1, termui.ColorEnabled(w))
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
		} else {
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
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func launchResourceBackground(ctx context.Context, config resourceConfig, directory string) (resourceRecord, error) {
	config.UID = newTaskUID()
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
	consoleLog(os.Stdout).Info().Msgf("Started %s/%s: %s", record.Kind, record.Name, cleanText(detail))
}

func (s *resourceService) peerTask(detail string) peerRecord {
	// Derive a stable mirror key without exposing the local control token.
	key := sha256.Sum256([]byte("peer:" + s.record.UID))
	return peerRecord{Direction: s.record.Direction, UID: s.record.UID, Version: version, Key: hex.EncodeToString(key[:16]), ID: s.record.Kind + "/" + s.record.Name, Manager: taskManagerLabel(), Detail: cleanText(detail)}
}
