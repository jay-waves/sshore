package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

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
		if err := paths.clear(); err != nil {
			return err
		}
		auditAction("account_state_reset", "kill")
		fmt.Println("Local ssho state and caches cleared.")
	} else if snapshot.Instance == "" {
		fmt.Println("No account daemon is running.")
	} else {
		auditAction("daemon_stopped", "kill")
		fmt.Println("Tasks ended; daemon stopped.")
	}
	return nil
}

func killRemoteAccount(ctx context.Context, route options, reset bool) error {
	query, cancel := context.WithTimeout(ctx, daemonRequestTimeout)
	defer cancel()
	link, err := openPeerControl(query, route)
	if err != nil {
		return err
	}
	defer link.close()
	var snapshot daemonSnapshot
	if link.rpc != nil {
		snapshot, err = peerCall[struct{}, daemonSnapshot](query, link, "Admin.Snapshot", struct{}{})
		if err != nil {
			return err
		}
	}
	var resources []resourceView
	local, err := existingDaemonRecord()
	if err == nil {
		if snapshot.Instance != "" && snapshot.Instance == local.UID {
			return fmt.Errorf("use local kill --all for this account daemon")
		}
		err = callDaemon(query, local.daemonEndpoint, "Resource.ForHost", route.host, &resources)
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := confirmDaemonShutdown(route.host, snapshot, resources, reset); err != nil {
		return err
	}
	action, cancelAction := context.WithTimeout(ctx, daemonRequestTimeout)
	defer cancelAction()
	if reset {
		stop := context.AfterFunc(action, func() { _ = link.ssh.Close() })
		defer stop()
		process, err := startRemoteService(action, link.ssh, remoteServiceSSHCommand, remoteServiceRequest{
			Release: version, Operation: "daemon-reset", Snapshot: &snapshot,
		}, os.Stderr)
		if err != nil {
			return err
		}
		if err := process.Wait(); err != nil {
			return err
		}
	} else if snapshot.Instance != "" {
		if _, err := peerCall[daemonSnapshot, daemonSnapshot](action, link, "Admin.Shutdown", snapshot); err != nil {
			return err
		}
		if err := waitRemoteDaemonShutdown(action, link.ssh, snapshot.Instance); err != nil {
			return err
		}
	}
	if err := stopConfirmedResources(ctx, resources); err != nil {
		return fmt.Errorf("local resource cleanup: %w", err)
	}
	if reset {
		auditAction("account_state_reset", "kill")
		fmt.Println("Remote ssho state and caches cleared.")
	} else if snapshot.Instance == "" {
		fmt.Println("No remote daemon is running.")
	} else {
		auditAction("daemon_stopped", "kill")
		fmt.Println("Tasks ended; daemon stopped.")
	}
	return nil
}

func confirmDaemonShutdown(host string, snapshot daemonSnapshot, resources []resourceView, reset bool) error {
	if !reset && len(snapshot.Tasks)+len(resources) == 0 {
		return nil
	}
	if host == "" {
		host = "local"
	}
	if reset {
		fmt.Fprintf(os.Stdout, "HOST  %s · ssho %s\n", cleanText(host), version)
	}
	if !reset && len(snapshot.Tasks) > 0 {
		printDaemonSnapshot(os.Stdout, host, snapshot)
	}
	if len(resources) > 0 {
		writeList(os.Stdout, inventory{Resources: resources}, 0, termui.ColorEnabled(os.Stdout))
	}
	question := "End the listed tasks and stop the daemon? [y/N]"
	if reset {
		target := "this account"
		if host != "" {
			target = cleanText(host)
		}
		question = fmt.Sprintf("End tasks and clear ssho state and caches for %s? [y/N]", target)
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
