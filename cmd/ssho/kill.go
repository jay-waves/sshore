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

func runTaskStops(parsed cliArguments) (int, error) {
	var route accountRoute
	var targets []selectedTask
	var ids []TaskID
	seen := make(map[TaskID]bool, len(parsed.killTargets))
	for i, selector := range parsed.killTargets {
		parsed.task = selector
		target, err := selectCLITask(parsed)
		if err != nil {
			return 2, err
		}
		o, err := resolveAccountRoute(parsed, target)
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
		if id == 0 || !o.local && !target.Hosted && target.Ref.Host == localInventoryHost {
			return 2, usage("invalid task identity")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		targets = append(targets, target)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	reply, err := stopTasks(ctx, route, ids)
	if err != nil {
		return 1, err
	}
	var failures []error
	if len(reply) != len(ids) {
		return 1, errors.New("invalid task stop response")
	}
	for i, result := range reply {
		target := targets[i]
		label := target.Ref.ID.String()
		if result != "" {
			failures = append(failures, fmt.Errorf("%s: %s", label, result))
			continue
		}
		switch {
		case target.Kind != "shell":
			printStoppedResource(target.Kind, target.Ref.ID.String())
		case !route.local || target.Hosted:
			fmt.Fprintf(os.Stdout, "Ended shell %s\n", label)
		}
		if target.Kind == "shell" && !route.local {
			if err := forgetShell(route.host, target.Ref.ID); err != nil {
				logutil.New(os.Stderr).Warn(fmt.Sprintf("Could not record shell exit: %s", cleanText(err.Error())))
			}
		}
	}
	if len(failures) != 0 {
		return 1, errors.Join(failures...)
	}
	return 0, nil
}

func stopTasks(ctx context.Context, route accountRoute, ids []TaskID) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, daemonRequestTimeout*time.Duration(1+len(ids)))
	defer cancel()
	if route.local {
		daemon, err := existingDaemon()
		if err != nil {
			return nil, err
		}
		return stopLocalTasks(ctx, daemon, ids)
	}
	peer, err := openPeerDaemon(ctx, route)
	if err != nil {
		return nil, err
	}
	defer peer.close()
	return callPeer[[]string](ctx, peer, "Task.Stop", ids)
}

func stopLocalTasks(ctx context.Context, daemon Daemon, ids []TaskID) ([]string, error) {
	var results []string
	err := callDaemon(ctx, daemon.DaemonEndpoint, "Task.Stop", ids, &results)
	return results, err
}

func runKillAll(o accountRoute, reset bool) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	if o.local {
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
	plan, err := readShutdownPlan(ctx)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := confirmDaemonShutdown("", plan, nil, reset); err != nil {
		return err
	}
	var paths resetPaths
	if reset {
		paths, err = prepareReset()
		if err != nil {
			return err
		}
	}
	if plan.Instance != "" {
		if err := requestDaemonShutdown(plan); err != nil {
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
	} else if plan.Instance == "" {
		fmt.Println("No account daemon is running.")
	} else {
		auditAction("daemon_stopped", "kill")
		fmt.Println("Tasks ended; daemon stopped.")
	}
	return nil
}

func killRemoteAccount(ctx context.Context, route accountRoute, reset bool) error {
	query, cancel := context.WithTimeout(ctx, daemonRequestTimeout)
	defer cancel()
	peer, err := openPeerDaemon(query, route)
	if err != nil {
		return err
	}
	defer peer.close()
	var plan shutdownPlan
	if peer.rpc != nil {
		plan, err = callPeer[shutdownPlan](query, peer, "Admin.Plan", struct{}{})
		if err != nil {
			return err
		}
	}
	var resources []TaskID
	local, err := existingDaemon()
	if err == nil {
		if plan.Instance != "" && plan.Instance == local.UID {
			return fmt.Errorf("use local kill --all for this account daemon")
		}
		err = callDaemon(query, local.DaemonEndpoint, "Resource.ForHost", route.host, &resources)
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := confirmDaemonShutdown(route.host, plan, resources, reset); err != nil {
		return err
	}
	action, cancelAction := context.WithTimeout(ctx, daemonRequestTimeout)
	defer cancelAction()
	if reset {
		stop := context.AfterFunc(action, func() { _ = peer.ssh.Close() })
		defer stop()
		process, err := startDial(action, peer.ssh, dialRequest{
			Operation: "reset", Plan: &plan,
		}, os.Stderr)
		if err != nil {
			return err
		}
		if err := process.Wait(); err != nil {
			return err
		}
	} else if plan.Instance != "" {
		if _, err := callPeer[struct{}](action, peer, "Admin.Shutdown", plan); err != nil {
			return err
		}
		if err := waitRemoteDaemonShutdown(action, peer.ssh, plan.Instance); err != nil {
			return err
		}
	}
	if len(resources) > 0 {
		cleanup, stop := context.WithTimeout(ctx, daemonRequestTimeout*time.Duration(len(resources)))
		defer stop()
		results, err := stopLocalTasks(cleanup, local, resources)
		if err != nil {
			return fmt.Errorf("local resource cleanup: %w", err)
		}
		var failures []error
		if len(results) != len(resources) {
			return errors.New("invalid task stop response")
		}
		for i, id := range resources {
			if results[i] != "" {
				failures = append(failures, fmt.Errorf("%s/%s: %s", id.Kind(), id, results[i]))
			} else {
				printStoppedResource(id.Kind().String(), id.String())
			}
		}
		if len(failures) > 0 {
			return errors.Join(failures...)
		}
	}
	if reset {
		auditAction("account_state_reset", "kill")
		fmt.Println("Remote ssho state and caches cleared.")
	} else if plan.Instance == "" {
		fmt.Println("No remote daemon is running.")
	} else {
		auditAction("daemon_stopped", "kill")
		fmt.Println("Tasks ended; daemon stopped.")
	}
	return nil
}

func confirmDaemonShutdown(host string, plan shutdownPlan, resources []TaskID, reset bool) error {
	active := len(plan.Tasks) + len(resources)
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

// Startup and owner locks exclude the only history writer.
func (p resetPaths) clear() error {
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

func resetRemoteState(plan shutdownPlan) error {
	paths, err := prepareReset()
	if err != nil {
		return err
	}
	startup, err := daemonFileLock("startup")
	if err != nil {
		return err
	}
	defer startup.Close()
	if plan.Instance != "" {
		if err := requestDaemonShutdown(plan); err != nil {
			return err
		}
	} else if _, err := existingDaemon(); !os.IsNotExist(err) {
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
