package main

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"os"
	"strings"

	"github.com/jay-waves/sshore/internal/shellproto"
	"github.com/shirou/gopsutil/v4/host"
)

// Peer advertisements are advisory; only daemon socket leases establish activity.
const maxRemoteTaskSize = 8192

type peerRecord = shellproto.PeerTask

type hostInfo = shellproto.HostInfo

func localHostname() string {
	name, _ := os.Hostname()
	return cleanText(name)
}

func localHostInfo() hostInfo {
	info := localHostPlatform()
	info.Hostname = localHostname()
	return info
}

func localHostPlatform() hostInfo {
	var info hostInfo
	if platform, _, version, err := host.PlatformInformation(); err == nil {
		if platform == "ubuntu" {
			platform = "Ubuntu"
		}
		platform = strings.TrimPrefix(platform, "Microsoft ")
		info.OS = strings.TrimSpace(platform + " " + version)
	}
	info.Arch, _ = host.KernelArch()
	if info.Arch == "x86_64" || info.Arch == "x86-64" {
		info.Arch = "amd64"
	}
	return info
}

func validateRemoteTask(t peerRecord) error {
	if t.UID == 0 {
		return fmt.Errorf("invalid peer identity")
	}
	if !validOpaqueUID(t.AccountID) || len(t.Detail) > 4096 {
		return fmt.Errorf("invalid peer task metadata")
	}
	if err := checkPeerVersion(t.Version, "resource manager"); err != nil {
		return err
	}
	switch t.Kind {
	case "mount", "tunnel":
	default:
		return fmt.Errorf("unsupported peer resource")
	}
	if t.Name != "" && validAlias(t.Name) != nil {
		return fmt.Errorf("invalid peer resource name")
	}
	if strings.ContainsAny(t.Detail, "\x00\r\n\x1b") {
		return fmt.Errorf("invalid peer display text")
	}
	data, e := json.Marshal(t)
	if e != nil || len(data) > maxRemoteTaskSize {
		return fmt.Errorf("peer task metadata is too large")
	}
	return nil
}
func beginIncomingTask(t peerRecord, onStop func()) func() {
	c, err := openActivity(context.Background(), leaseRequest{Peer: &t})
	if err != nil {
		return func() {}
	}
	stop, _, err := acceptActivityLeaseControl(context.Background(), c, onStop)
	if err != nil {
		return func() {}
	}
	return stop
}

func beginIncomingMountTask(data jsontext.Value) func() {
	var task peerRecord
	if len(data) > maxRemoteTaskSize || json.Unmarshal(data, &task) != nil || task.Kind != "mount" {
		return func() {}
	}
	return beginIncomingTask(task, nil)
}
