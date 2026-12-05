package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/jay-waves/sshore/internal/release"
	deployment "github.com/jay-waves/sshore/internal/release/remote"
	sshio "github.com/jay-waves/sshore/internal/ssh"
)

type remoteResetSnapshot struct {
	Version, Instance string
	Tasks             []jsontext.Value
}

type remoteResetReply struct {
	Snapshot remoteResetSnapshot
	Error    string
}

type reviewedRemoteReset struct {
	release  string
	command  string
	snapshot remoteResetSnapshot
}

func clearIdleRemoteReleases(ctx context.Context, client *sshio.Client, host, id string, versions []string) error {
	var idle []reviewedRemoteReset
	for _, deployed := range versions {
		order, _ := release.Compare(deployed, version)
		if order >= 0 {
			continue
		}
		target, err := reviewRemoteReset(ctx, client, id, deployed)
		if errors.Is(err, deployment.ErrMissing) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot check remote sshore %s: %w", deployed, err)
		}
		if n := len(target.snapshot.Tasks); n != 0 {
			return fmt.Errorf("remote sshore %s still has %d task(s); end them or run sshore kill %s --all --reset before upgrading", deployed, n, cleanText(host))
		}
		idle = append(idle, target)
	}
	for _, target := range idle {
		if err := applyRemoteReset(ctx, client, id, target); err != nil {
			return fmt.Errorf("cannot remove idle remote sshore %s: %w", target.release, err)
		}
	}
	return nil
}

func resetRemoteDeployments(ctx context.Context, client *sshio.Client, host string, local []resourceView) error {
	id, err := deploymentClientID()
	if err != nil {
		return err
	}
	versions, err := deployment.Versions(ctx, client, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "HOST  %s\n", cleanText(host))
	var reviewed []reviewedRemoteReset
	var failures []error
	for _, release := range versions {
		target, err := reviewRemoteReset(ctx, client, id, release)
		if err != nil {
			failures = append(failures, fmt.Errorf("remote release %s retained: %w", release, err))
			fmt.Fprintf(os.Stdout, "  sshore %s (unavailable)\n", release)
			continue
		}
		fmt.Fprintf(os.Stdout, "  sshore %s\n", release)
		reviewed = append(reviewed, target)
	}

	question := fmt.Sprintf("End tasks and remove this client's reviewed sshore releases and related local resources for %s? [y/N]", cleanText(host))
	if err := confirmShutdown(question); err != nil {
		return err
	}
	for _, target := range reviewed {
		err := applyRemoteReset(ctx, client, id, target)
		if err != nil {
			failures = append(failures, fmt.Errorf("remote release %s retained: %w", target.release, err))
			continue
		}
		fmt.Fprintf(os.Stdout, "Removed remote sshore %s.\n", target.release)
	}
	if err := stopConfirmedResources(ctx, local); err != nil {
		failures = append(failures, fmt.Errorf("local resource cleanup: %w", err))
	}
	if err := errors.Join(failures...); err != nil {
		return err
	}
	auditAction("account_state_reset", "kill")
	if len(reviewed) == 0 {
		fmt.Println("No remote sshore releases were found.")
	}
	return nil
}

func reviewRemoteReset(ctx context.Context, client *sshio.Client, id, targetRelease string) (reviewedRemoteReset, error) {
	var target reviewedRemoteReset
	home, _, err := deployment.Prepare(ctx, client, id, targetRelease, deploymentReleaseBase, false, release.AssetProgress{}, nil, nil)
	if err != nil {
		return target, err
	}
	command, err := deployment.Command(home, id, targetRelease, remoteServiceCommand)
	if err != nil {
		return target, err
	}
	process, decoder, snapshot, err := openRemoteReset(ctx, client, command, targetRelease)
	if err != nil {
		return target, err
	}
	defer process.CloseAndWait()
	// Release this SSH channel before reviewing the next version. Each
	// approval rechecks the saved snapshot against a fresh admin exchange.
	if err := writeControlJSON(process, false); err != nil {
		return target, err
	}
	var declined remoteResetReply
	if err := json.UnmarshalDecode(decoder, &declined); err != nil {
		return target, err
	}
	if err := process.Wait(); err != nil {
		return target, err
	}
	return reviewedRemoteReset{release: targetRelease, command: command, snapshot: snapshot}, nil
}

func openRemoteReset(ctx context.Context, client *sshio.Client, command, release string) (*sshio.Process, *jsontext.Decoder, remoteResetSnapshot, error) {
	req := remoteServiceRequest{Release: release, Operation: "daemon-admin", Mode: "reset"}
	process, err := startRemoteService(ctx, client, command, req, os.Stderr)
	if err != nil {
		return nil, nil, remoteResetSnapshot{}, err
	}
	decoder := jsontext.NewDecoder(process)
	var reply remoteResetReply
	err = json.UnmarshalDecode(decoder, &reply)
	if err == nil && reply.Error != "" {
		err = errors.New(reply.Error)
	}
	if err != nil {
		_ = process.CloseAndWait()
		return nil, nil, remoteResetSnapshot{}, err
	}
	return process, decoder, reply.Snapshot, nil
}

func applyRemoteReset(ctx context.Context, client *sshio.Client, id string, target reviewedRemoteReset) error {
	process, decoder, snapshot, err := openRemoteReset(ctx, client, target.command, target.release)
	if err != nil {
		return err
	}
	defer process.CloseAndWait()
	if target.snapshot.Instance != snapshot.Instance || !slices.EqualFunc(target.snapshot.Tasks, snapshot.Tasks, func(a, b jsontext.Value) bool { return string(a) == string(b) }) {
		return fmt.Errorf("remote tasks changed; review again")
	}
	if err := writeControlJSON(process, true); err != nil {
		return err
	}
	var reply remoteResetReply
	if err := json.UnmarshalDecode(decoder, &reply); err != nil {
		return err
	}
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	if err := process.Wait(); err != nil {
		return err
	}
	return deployment.Remove(ctx, client, id, target.release)
}
