package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/sys"
)

func requestDaemonShutdown(expected shutdownPlan) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	record, err := existingDaemon()
	if err != nil {
		return err
	}
	if record.UID != expected.Instance {
		return fmt.Errorf("daemon changed; review again")
	}
	dir, err := daemonLocation()
	if err != nil {
		return err
	}
	return sys.WaitForDaemonShutdown(ctx, record.ManagerPID, func() error {
		return shutdownDaemonEndpoint(ctx, dir, record, expected)
	})
}

func shutdownDaemonEndpoint(ctx context.Context, dir string, record Daemon, expected shutdownPlan) error {
	// The account lock file survives shutdown and reset. Keep its identity
	// until ownership is released, then close it before any process-exit wait.
	owner, err := openDaemonOwner(dir)
	if err != nil {
		return err
	}
	defer owner.Close()
	if err := callDaemon(ctx, record.DaemonEndpoint, "Admin.Shutdown", expected, &struct{}{}); err != nil {
		return err
	}
	recordPath := filepath.Join(dir, "daemon.json")
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		lockErr := owner.TryLock()
		if lockErr == nil {
			return nil
		}
		if !errors.Is(lockErr, sys.ErrFileLockBusy) {
			return lockErr
		}
		// Locator removal precedes owner release; absence alone is not exit.
		r, err := readDaemon(recordPath)
		if err != nil && !os.IsNotExist(err) {
			select {
			case <-ctx.Done():
				return fmt.Errorf("daemon did not release its account endpoint")
			case <-tick.C:
				continue
			}
		}
		if err == nil && r.UID != expected.Instance {
			return fmt.Errorf("daemon changed during shutdown; review again")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daemon did not release its account endpoint")
		case <-tick.C:
		}
	}
}

// A task ID already includes its kind. Compare the approved IDs under the admission lock.
type shutdownPlan struct {
	ProtocolVersion uint32
	Instance        string
	Tasks           []TaskID
}

func (s *daemonTasks) shutdownPlan(record Daemon) shutdownPlan {
	s.mu.Lock()
	defer s.mu.Unlock()
	return shutdownPlan{ProtocolVersion: record.ProtocolVersion, Instance: record.UID, Tasks: slices.Sorted(maps.Keys(s.entries))}
}

func readShutdownPlan(ctx context.Context) (shutdownPlan, error) {
	r, err := existingDaemon()
	if err != nil {
		return shutdownPlan{}, err
	}
	var plan shutdownPlan
	err = callDaemon(ctx, r.DaemonEndpoint, "Admin.Plan", struct{}{}, &plan)
	return plan, err
}

var errShutdownChanged = errors.New("tasks changed; review again")

// A signal delivered to this process has no external review. An administrative
// request supplies the exact task set the user approved.
func (s *daemonTasks) beginShutdown(review *shutdownPlan) ([]daemonTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if review != nil && !slices.Equal(slices.Sorted(maps.Keys(s.entries)), review.Tasks) {
		return nil, errShutdownChanged
	}
	if s.draining {
		return nil, fmt.Errorf("daemon is already shutting down")
	}
	s.draining = true
	return slices.Collect(maps.Values(s.entries)), nil
}

func (s *daemonTasks) resumeAdmission() {
	s.mu.Lock()
	s.draining = false
	s.mu.Unlock()
}

func (s *daemonTasks) isShuttingDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

func (s *daemonTasks) shutdown(record Daemon, expected shutdownPlan) error {
	if record.ProtocolVersion != expected.ProtocolVersion || record.UID != expected.Instance {
		return errShutdownChanged
	}
	return s.stopTasks(&expected)
}

func (s *daemonTasks) stopTasks(review *shutdownPlan) error {
	stops, err := s.beginShutdown(review)
	if err != nil {
		return err
	}
	if len(stops) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	result := make(chan error)
	go func() {
		var workers sync.WaitGroup
		failures := make([]error, len(stops))
		for i, task := range stops {
			workers.Go(func() {
				if err := task.stopTask(); err != nil {
					failures[i] = fmt.Errorf("task stop failed: %w", err)
				}
			})
		}
		workers.Wait()
		err := errors.Join(failures...)
		if err != nil {
			s.resumeAdmission()
		}
		select {
		case result <- err:
		case <-ctx.Done():
			// The caller timed out. Admission stays closed until all stops finish.
			if err == nil {
				s.resumeAdmission()
			}
		}
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return fmt.Errorf("daemon task cleanup timed out; shutdown stopped")
	}
}
