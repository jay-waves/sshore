package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
)

func runDaemonResource(c net.Conn, request localDaemonRequest, tasks *daemonTasks) (result error) {
	enc := jsontext.NewEncoder(c)
	defer func() {
		if result != nil {
			termui.Log(tasks.log, canonicalTaskCode(taskKey(request.Resource.UID)), termui.Error, "%s", result)
			_ = json.MarshalEncode(enc, resourceStartup{Error: result.Error()})
		}
	}()
	config := *request.Resource
	kind := config.kind()
	if !validTaskUID(config.UID) {
		return fmt.Errorf("invalid resource task ID")
	}
	record := resourceRecord{UID: config.UID, Kind: kind}
	switch kind {
	case "forward":
		f := config.Forward
		record.Name, record.Host, record.Direction = f.Name, f.Host, f.direction()
	case "mount":
		m := config.Mount
		record.Name, record.Host, record.ReadOnly, record.Direction = m.Name, m.Host, m.ReadOnly, "<-"
	default:
		return errors.New("invalid resource configuration")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task, err := tasks.registerResource(record, cancel)
	if err != nil {
		return err
	}
	defer tasks.finishResource(task)
	defer func() { _ = c.SetReadDeadline(time.Now()) }()
	if config.Mount != nil {
		mount := *config.Mount
		mount.Name = task.taskName()
		config.Mount = &mount
	} else {
		forward := *config.Forward
		forward.Name = task.taskName()
		config.Forward = &forward
	}
	log := termui.NewLogWriter(tasks.log, canonicalTaskCode(taskKey(config.UID)), termui.Error)
	defer log.Flush()
	return tasks.superviseResourceWorker(ctx, config, enc, c, log, request, task)
}

func awaitResourceCommit(read func(any) error, abandon func()) <-chan error {
	ack := make(chan error, 1)
	go func() {
		var answer string
		err := read(&answer)
		if err == nil && answer != "commit" {
			err = fmt.Errorf("invalid startup acknowledgement")
		}
		if err != nil {
			abandon()
		}
		ack <- err
	}()
	return ack
}

func (s *daemonTasks) handoffResource(ctx context.Context, c net.Conn, enc *jsontext.Encoder, task *daemonResourceTask, ready resourceRecord, ack <-chan error, stop func() error) error {
	task.mu.Lock()
	task.record.Detail, task.record.Remote, task.record.Mountpoint = ready.Detail, ready.Remote, ready.Mountpoint
	record := task.record
	task.mu.Unlock()
	s.inventoryChanged(record.UID)
	if err := json.MarshalEncode(enc, record); err != nil {
		return err
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case err := <-ack:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("resource startup acknowledgement timed out")
	}
	task.stopMu.Lock()
	if ctx.Err() != nil {
		task.stopMu.Unlock()
		return fmt.Errorf("resource stopped during startup")
	}
	task.stop = stop
	task.stopMu.Unlock()

	// The daemon owns the committed task even if the initiator loses its reply.
	_ = json.MarshalEncode(enc, resourceCommitReply{Started: true})
	_ = c.Close()
	return nil
}

const resourceWorkerExitGrace = 15 * time.Second

func (tasks *daemonTasks) superviseResourceWorker(ctx context.Context, config resourceConfig, enc *jsontext.Encoder, c net.Conn, log io.Writer, request localDaemonRequest, task *daemonResourceTask) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "daemon", config.kind())
	sys.DetachWorker(cmd)
	cmd.Dir = request.Record.Directory
	cmd.Env = request.Env
	cmd.Stderr = log
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	// Keep the read end independent of Cmd.Wait so a control request can
	// consume the worker's final reply after it exits.
	output, childOutput, err := os.Pipe()
	if err != nil {
		return err
	}
	defer output.Close()
	defer childOutput.Close()
	cmd.Stdout = childOutput
	childInput := jsontext.NewEncoder(input)
	child := jsontext.NewDecoder(output)
	owner, releaseWorker := context.WithCancel(ctx)
	defer releaseWorker()
	if err = cmd.Start(); err != nil {
		return err
	}
	childOutput.Close()
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
		releaseWorker()
	}()
	killWorker := func() {
		_ = cmd.Process.Kill()
		_ = input.Close()
		_ = output.Close()
	}
	context.AfterFunc(owner, func() {
		input.Close()
		timer := time.NewTimer(resourceWorkerExitGrace)
		defer timer.Stop()
		select {
		case <-exited:
		case <-timer.C:
			killWorker()
		}
	})
	var control sync.Mutex
	defer func() {
		releaseWorker()
		<-exited
		// The worker has exited. Let any control call consume its final reply
		// before closing the read end.
		control.Lock()
		output.Close()
		control.Unlock()
	}()
	// Watch the initiator before writing to the worker, so cancellation also
	// interrupts a blocked configuration write.
	dec := jsontext.NewDecoder(io.LimitReader(c, daemonBodyLimit))
	configured := make(chan struct{})
	commit := awaitResourceCommit(func(value any) error {
		for {
			frame, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if config.Mount == nil || frame.Kind() != '{' {
				return json.Unmarshal(frame, value)
			}
			<-configured
			if err := childInput.WriteValue(frame); err != nil {
				return err
			}
		}
	}, releaseWorker)
	if err = json.MarshalEncode(childInput, config); err != nil {
		close(configured)
		return err
	}
	close(configured)
	var startup resourceStartup
	for {
		var event workerStartupEvent
		if err := json.UnmarshalDecode(child, &event); err != nil {
			return err
		}
		switch event.Type {
		case workerPaths:
			if err := json.MarshalEncode(enc, event.resourceStartup); err != nil {
				return err
			}
			continue
		case workerStartup:
			startup = event.resourceStartup
		default:
			return fmt.Errorf("unexpected worker startup event %q", event.Type)
		}
		break
	}
	if startup.Error != "" {
		return json.MarshalEncode(enc, startup)
	}
	stop := func() error {
		if config.Forward != nil {
			releaseWorker()
			return nil
		}
		control.Lock()
		defer control.Unlock()
		// A hung worker cannot keep daemon task control blocked on its pipe.
		timer := time.AfterFunc(resourceStopTimeout, killWorker)
		defer timer.Stop()
		if err := json.MarshalEncode(childInput, "kill"); err != nil {
			return err
		}
		var reply resourceReply
		if err := json.UnmarshalDecode(child, &reply); err != nil {
			return fmt.Errorf("resource worker stopped without a stop result: %w", err)
		}
		if reply.Error != "" {
			return errors.New(reply.Error)
		}
		releaseWorker()
		return nil
	}
	if err = tasks.handoffResource(owner, c, enc, task, startup.resourceRecord, commit, stop); err != nil {
		return err
	}
	<-exited
	return nil
}
