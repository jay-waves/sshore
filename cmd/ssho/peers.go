package main

import (
	json "encoding/json/v2"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/host"
)

// Peer advertisements are advisory; only daemon socket leases establish activity.
type peerRecord = PeerTask
type hostInfo = HostInfo

const maxRemoteTaskSize = 8192

func localHostname() string {
	name, _ := os.Hostname()
	return cleanText(name)
}

func localHostInfo() hostInfo {
	info := localHostPlatform()
	info.Hostname = localHostname()
	info.Arch = runtime.GOARCH
	if distro := os.Getenv("WSL_DISTRO_NAME"); distro != "" {
		info.Hostname = cleanText(distro)
		info.Address = "wsl"
		if current, err := user.Current(); err == nil {
			info.User = cleanText(current.Username)
		}
	}
	if uptime, err := host.Uptime(); err == nil {
		info.Uptime = formatUptime(uptime)
	}
	return info
}

func formatUptime(seconds uint64) string {
	d := time.Duration(seconds) * time.Second
	days := int(d / (24 * time.Hour))
	d %= 24 * time.Hour
	if days > 0 {
		return fmt.Sprintf("%dd %02d:%02d", days, int(d/time.Hour), int(d/time.Minute)%60)
	}
	return fmt.Sprintf("%02d:%02d", int(d/time.Hour), int(d/time.Minute)%60)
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
	return info
}

func validateRemoteTask(t peerRecord) error {
	if t.UID == 0 {
		return fmt.Errorf("invalid peer identity")
	}
	if !validOpaqueUID(t.AccountID) || len(t.Detail) > 4096 {
		return fmt.Errorf("invalid peer task metadata")
	}
	if err := checkPeerProtocol(t.ProtocolVersion, "resource manager"); err != nil {
		return err
	}
	switch t.Kind {
	case "mount", "tunnel":
	default:
		return fmt.Errorf("unsupported peer resource")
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
