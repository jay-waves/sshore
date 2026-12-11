package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

type taskStopSelection struct {
	task selectedTask
	conn options
}

func runTaskStops(parsed cliArguments) (int, error) {
	var route options
	var targets []taskStopSelection
	seen := make(map[TaskID]bool, len(parsed.killTargets))
	for i, selector := range parsed.killTargets {
		parsed.task = selector
		target, err := selectCLITask(parsed)
		if err != nil {
			return 2, err
		}
		o, err := shellOptions(parsed, target)
		if err != nil {
			return 2, err
		}
		if i == 0 {
			route = o
		} else if o.local != route.local || o.host != route.host || o.sshDirectory != route.sshDirectory ||
			!slices.Equal(o.ssh, route.ssh) {
			return 2, usage("kill batch requires one account daemon and SSH route")
		}
		id := target.Ref.ID
		if id == 0 || !o.local && id != o.instance {
			return 2, usage("invalid task identity")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		targets = append(targets, taskStopSelection{task: target, conn: o})
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var reply resourceReply
	var err error
	if route.local {
		reply, err = requestTaskStops(ctx, taskStopIDs(targets))
	} else {
		reply, err = remoteTaskStops(ctx, route, taskStopIDs(targets))
	}
	if err != nil {
		return 1, err
	}
	if reply.Error != "" {
		return 1, errors.New(reply.Error)
	}
	if len(reply.Results) != len(targets) {
		return 1, errors.New("invalid task stop response")
	}
	var failures []error
	for i, result := range reply.Results {
		target := targets[i]
		label := target.task.Ref.ID.String()
		if target.task.Name != "" {
			label = fmt.Sprintf("%s (%s)", cleanText(target.task.Name), label)
		}
		if result.Error != "" {
			failures = append(failures, fmt.Errorf("%s: %s", label, result.Error))
			continue
		}
		switch {
		case result.Retained:
			fmt.Fprintf(os.Stdout, "Disconnected %s. Mountpoint retained.\n", label)
		case target.task.Ref.ID == 0:
			fmt.Fprintf(os.Stdout, "Ended %s\n", label)
		case target.task.Kind != "shell":
			resource := resourceMutation{Kind: target.task.Kind, Name: target.task.Name, ID: target.task.Ref.ID}
			printStoppedResource(target.task.Kind, resource.displayName())
		case !route.local || target.task.Hosted:
			fmt.Fprintf(os.Stdout, "Ended shell %s\n", label)
		}
		if err := rememberShellExit(target.conn); err != nil {
			logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not record shell exit: %s", cleanText(err.Error())))
		}
	}
	if len(failures) != 0 {
		return 1, errors.Join(failures...)
	}
	return 0, nil
}

func taskStopIDs(targets []taskStopSelection) []TaskID {
	ids := make([]TaskID, len(targets))
	for i, target := range targets {
		ids[i] = target.task.Ref.ID
	}
	return ids
}

func requestTaskStops(ctx context.Context, ids []TaskID) (resourceReply, error) {
	if len(ids) == 0 {
		return resourceReply{}, errors.New("no tasks selected")
	}
	record, err := existingDaemonRecord()
	if err != nil {
		return resourceReply{}, err
	}
	// Each stop may need its full cleanup window before the next one begins.
	timeout := daemonRequestTimeout * time.Duration(len(ids))
	var reply resourceReply
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = callDaemon(callCtx, record.daemonEndpoint, "Task.Stop", ids, &reply)
	return reply, err
}

func remoteTaskStops(ctx context.Context, route options, ids []TaskID) (resourceReply, error) {
	timeout := daemonRequestTimeout * time.Duration(1+len(ids))
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	link, err := openPeerControl(callCtx, route)
	if err != nil {
		return resourceReply{}, err
	}
	defer link.close()
	return peerCall[[]TaskID, resourceReply](callCtx, link, "Task.Stop", ids)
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
	active := len(snapshot.Tasks) + len(resources)
	if !reset && active == 0 {
		return nil
	}
	if host == "" {
		host = "local"
	}
	if reset {
		fmt.Fprintf(os.Stdout, "HOST  %s · ssho %s\n", cleanText(host), version)
	}
	question := fmt.Sprintf("End %d active ssho tasks on %s and stop the daemon? [y/N]", active, cleanText(host))
	if reset {
		question = fmt.Sprintf("End %d active ssho tasks and clear state and caches for %s? [y/N]", active, cleanText(host))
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

type resetPaths struct {
	state, account, legacy string
}

func requireLocalMaintenance(command string) error {
	if shellIDFromEnvironment() != 0 || taskNumber(os.Getenv("SSHO")) != 0 {
		return fmt.Errorf("run %s outside managed shells; it ends their tasks", command)
	}
	return nil
}

// Resolve the running daemon's state directory before shutdown removes its record.
func prepareReset() (resetPaths, error) {
	root, err := statePath("")
	if err != nil {
		return resetPaths{}, err
	}
	account, err := daemonLocation()
	if err != nil {
		return resetPaths{}, err
	}
	root, err = validateResetDirectory(root)
	if err != nil {
		return resetPaths{}, err
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return resetPaths{}, err
	}
	legacy := filepath.Join(base, "ssho")
	if filepath.Clean(legacy) != filepath.Clean(root) && !resetContains(legacy, account) {
		legacy, err = validateResetDirectory(legacy)
		if err != nil {
			return resetPaths{}, err
		}
	} else {
		legacy = ""
	}
	return resetPaths{state: root, account: account, legacy: legacy}, nil
}

// clear runs with startup and owner locked. The history lock lives outside
// state so reset can remove the complete state directory while holding it.
func (p resetPaths) clear() error {
	historyPath, err := historyLockPath()
	if err != nil {
		return err
	}
	history, err := lockStateFile(historyPath)
	if err != nil {
		return err
	}
	defer history.Close()
	if err := os.RemoveAll(p.state); err != nil {
		return err
	}
	if p.legacy != "" && filepath.Clean(p.legacy) != filepath.Clean(p.state) {
		if err := os.RemoveAll(p.legacy); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(p.account, "daemon.json")); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// State roots must be dedicated directories, never a home directory,
// filesystem root, or an ancestor containing the installed executable.
func validateResetDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	if absolute == filepath.Dir(absolute) || resetContains(absolute, home) || resetContains(absolute, executable) {
		return "", fmt.Errorf("refusing to reset unsafe state directory: %s", path)
	}
	info, err := os.Lstat(absolute)
	if os.IsNotExist(err) {
		return absolute, nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("reset requires a real application directory: %s", path)
	}
	return absolute, sys.EnsurePrivateStatePath(absolute, true)
}

func resetContains(parent, path string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(relative)
}

func resetRemoteState(snapshot daemonSnapshot) error {
	paths, err := prepareReset()
	if err != nil {
		return err
	}
	startup, err := daemonFileLock("startup")
	if err != nil {
		return err
	}
	defer startup.Close()
	if snapshot.Instance != "" {
		if err := requestDaemonShutdown(snapshot); err != nil {
			return err
		}
	} else if _, err := existingDaemonRecord(); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("remote daemon changed; review again")
	}
	owner, err := daemonFileLock("owner")
	if err != nil {
		return err
	}
	defer owner.Close()
	return paths.clear()
}
