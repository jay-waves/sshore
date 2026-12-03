package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/user"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/tmux"
	"golang.org/x/term"
)

const maxRouteLocations = 32

type accountLocation struct {
	Host, Account string `json:",omitempty"`
}

type shellLocation struct {
	Current        accountLocation
	Instance, Name string            `json:",omitempty"`
	State          string            `json:",omitempty"`
	Route          []accountLocation `json:",omitempty"`
	ApprovalClient *accountLocation  `json:",omitempty"`
}

func currentAccountLocation() accountLocation {
	location := accountLocation{Host: localHostname()}
	if account, err := user.Current(); err == nil {
		location.Account = cleanText(account.Username)
	}
	return location
}

func (a accountLocation) String() string {
	switch {
	case a.Host == "" && a.Account == "":
		return "unknown"
	case a.Host == "":
		return cleanText(a.Account) + "@unknown host"
	case a.Account == "":
		return "unknown account@" + cleanText(a.Host)
	default:
		return cleanText(a.Account) + "@" + cleanText(a.Host)
	}
}

func (w shellLocation) format(interactive, color bool, cols int) string {
	shell, route, approval := "none", "none", "none"
	if w.Instance != "" {
		if interactive {
			shell = cleanText(w.Instance)
			if w.Name != "" && w.Name != w.Instance {
				shell = termui.Render(color, termui.Heading, cleanText(w.Name)) + " · " + shell
			}
		} else {
			shell = taskDisplayID(w.Instance, w.Name, false)
		}
		if w.State != tmux.StateActive {
			shell += " [" + cleanText(w.State) + "]"
		}
	} else if w.State == taskUnknown {
		shell, route, approval = "unconfirmed", "unknown", "unknown"
	}
	if len(w.Route) > 0 {
		parts := make([]string, len(w.Route))
		for i, location := range w.Route {
			parts[i] = location.String()
		}
		arrow := " -> "
		if interactive {
			arrow = termui.Render(color, termui.Muted, " → ")
		}
		route = strings.Join(parts, arrow)
	}
	if w.ApprovalClient != nil {
		approval = w.ApprovalClient.String()
	}
	if !interactive {
		return fmt.Sprintf("Current: %s\nShell: %s\nKnown route: %s\n:: approval client: %s", w.Current, shell, route, approval)
	}

	title := termui.Render(color, termui.Accent, w.Current.String())
	if w.Instance == "" && w.State != taskUnknown {
		return title + "\n  " + termui.Render(color, termui.Muted, "No managed shell")
	}
	return title + whereRow("Shell", shell, color, cols) + whereRow("Route", route, color, cols) +
		whereRow(":: approval", approval, color, cols)
}

func whereRow(label, value string, color bool, cols int) string {
	prefix := fmt.Sprintf("  %-11s  ", label)
	if valueWidth := cols - len(prefix); valueWidth > 0 {
		value = strings.ReplaceAll(ansi.Wrap(value, valueWidth, ""), "\n", "\n"+strings.Repeat(" ", len(prefix)))
	}
	return "\n" + termui.Render(color, termui.Muted, prefix) + value
}

func runWhere(cliArguments) (int, error) {
	fd := int(os.Stdout.Fd())
	location := invokingShellLocation(currentAccountLocation())
	cols, _, _ := term.GetSize(fd)
	_, err := fmt.Fprintln(os.Stdout, location.format(term.IsTerminal(fd), termui.ColorEnabled(os.Stdout), cols))
	return 0, err
}

func invokingShellLocation(here accountLocation) shellLocation {
	location := shellLocation{Current: here}
	hosted, native := os.Getenv("SSHORE_SOCKET"), os.Getenv("SSHORE_LOCAL_SESSION")
	if hosted == "" && native == "" {
		return location
	}
	location.State = taskUnknown
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var c net.Conn
	var id string
	var err error
	if hosted != "" {
		id = hosted
		c, err = dialHostedTask(ctx, id, time.Second)
	} else {
		c, id, err = openNativeShell(ctx, "", native)
	}
	if err != nil {
		return location
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	reply, err := exchangeRouteRequest(c, message{Type: "where", SoftwareVersion: version})
	if err != nil || reply.Type != "where" || reply.Location == nil || reply.Location.Instance != id ||
		checkPeerVersion(reply.SoftwareVersion, "shell daemon") != nil {
		return location
	}
	return *reply.Location
}

// Attachment routes describe independent SSH sessions. A same-host terminal
// switch preserves the launcher's route and leaves its final hop to the daemon.
func attachmentLocationRoute(launcher shellLocation, local bool) []accountLocation {
	route := []accountLocation{launcher.Current}
	if launcher.State == tmux.StateActive && len(launcher.Route) > 0 {
		route = launcher.Route
	}
	if local {
		route = route[:len(route)-1]
	}
	return route[max(0, len(route)-maxRouteLocations+1):]
}

func validatedLocationRoute(route []accountLocation) []accountLocation {
	if len(route) >= maxRouteLocations {
		return nil
	}
	for _, location := range route {
		if len(location.Host) > 256 || len(location.Account) > 256 {
			return nil
		}
	}
	return route
}

func (s *shellTask) where(expected *attachment) shellLocation {
	location := shellLocation{Current: currentAccountLocation()}
	_ = s.session.Inspect(func(state tmux.Snapshot) error {
		location.Instance, location.Name, location.State = state.ID, state.Name, state.State
		if state.Stopping {
			location.State = "stopping"
			return nil
		}
		active := s.frontend(state.Active)
		if active == nil || expected != nil && active != expected {
			if state.State == tmux.StateActive {
				location.State = taskUnknown
			}
			return nil
		}
		location.Route = append(location.Route, active.sourceRoute...)
		location.Route = append(location.Route, location.Current)
		if active.canApprove {
			location.ApprovalClient = &active.sourceLocation
		}
		return nil
	})
	return location
}
