package main

import (
	"os"
	"strings"
)

// runRemoteMountApproval lets an attached remote shell ask the local client to export
// its home directory back to the remote host.
func runRemoteMountApproval(parsed cliArguments) (int, error) {
	if len(parsed.operands) != 1 || parsed.operand(0) != "::" {
		return 2, usage("usage: ssho mount ::")
	}
	if !currentShell().Hosted {
		if distro := strings.TrimSpace(os.Getenv("WSL_DISTRO_NAME")); distro != "" {
			return 2, usage("mount :: is unnecessary in WSL %s; Windows drives are available under /mnt (for example /mnt/c). Use `ssho mount HOST` to mount an SSH host.", distro)
		}
		return 2, usage("mount :: is available from an attached remote shell")
	}
	if len(parsed.ssh) != 0 || len(parsed.values) > 1 || len(parsed.values) == 1 && !parsed.has("--name") {
		return 2, usage("mount :: does not accept options")
	}

	return requestMountApproval(operation{Kind: "mount-reverse", Path: "/", Name: parsed.value("--name", "")})
}

func runRemoteNetworkApproval(protocol, name string) (int, error) {
	if !currentShell().Hosted {
		return 2, usage("tunnel :: is available from an attached remote shell")
	}
	if protocol != "tcp" && protocol != "udp" {
		return 2, usage("tunnel protocol must be tcp or udp")
	}
	backend, ok := tunnelBackend.(reverseTunnelPlatform)
	if !ok {
		return 1, errReverseTunUnsupported
	}
	return backend.startReverse(protocol, name)
}
