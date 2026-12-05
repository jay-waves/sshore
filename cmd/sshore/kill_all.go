package main

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	deployment "github.com/jay-waves/sshore/internal/release/remote"
	transportio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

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
	connection := remoteService(sshConnectionOptions(o), request)
	connection = withSSHDiagnostics(connection, os.Stderr, nil)
	client, err := transportio.Dial(ctx, connection)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	if reset {
		return resetRemoteDeployments(ctx, client, o.host, local)
	}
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
	if err := confirmDaemonShutdown(o.host, snapshot, local, false); err != nil {
		return err
	}
	if process != nil && snapshot.Instance != "" {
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
	if snapshot.Instance == "" {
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
	if host == "" {
		host = "local"
	}
	if reset {
		fmt.Fprintf(os.Stdout, "HOST  local · sshore %s\n", version)
	}
	if !reset && len(snapshot.Tasks) > 0 {
		printDaemonSnapshot(os.Stdout, host, snapshot)
	}
	if len(resources) > 0 {
		writeList(os.Stdout, inventory{Resources: resources}, 0, termui.ColorEnabled(os.Stdout))
	}
	question := "End the listed tasks and stop the daemon? [y/N]"
	if reset {
		question = "End tasks and clear local sshore state and caches? [y/N]"
	}
	return confirmShutdown(question)
}

func confirmShutdown(question string) error {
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
	for _, task := range snapshot.Tasks {
		table = append(table, []termui.TableCell{{Text: taskDisplayID(task.ID.String(), task.Name, false)}, {Text: task.Kind}})
	}
	termui.WriteTable(w, table, 0, -1, termui.ColorEnabled(w))
}
