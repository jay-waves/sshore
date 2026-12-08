package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	logutil "github.com/jay-waves/sshore/internal/log"
	sshio "github.com/jay-waves/sshore/internal/ssh"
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
			printStoppedResource(target.task.Kind, target.task.Name)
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
	err = daemonJSONWithTimeout(ctx, timeout, record, "/tasks/stop", ids, &reply)
	return reply, err
}

func remoteTaskStops(ctx context.Context, route options, ids []TaskID) (resourceReply, error) {
	conn := remoteService(sshConnectionOptions(route), remoteServiceRequest{
		Operation: "task-stop", TaskIDs: ids,
	})
	p, err := sshio.Start(ctx, withSSHDiagnostics(conn, os.Stderr, nil), os.Stderr)
	if err != nil {
		return resourceReply{}, err
	}
	defer p.CloseAndWait()
	var reply resourceReply
	if err := readControlJSON(p, &reply); err != nil {
		return reply, fmt.Errorf("read task stop results: %w", err)
	}
	return reply, p.Wait()
}
