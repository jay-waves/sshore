package main

import (
	"cmp"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/termui"
	"golang.org/x/term"
)

func runPSList(_ cliArguments) (int, error) {
	inv, err := collectInventory(true)
	writeList(os.Stdout, inv, shellIDFromEnvironment(), termui.ColorEnabled(os.Stdout))
	if err != nil {
		return 1, err
	}
	return 0, nil
}

type taskTableRow struct {
	uid, kind, owner, state, stack, detail string
	position                               int
	current                                bool
}

func writeList(out io.Writer, inv inventory, current TaskID, color bool) {
	screenWidth := 0
	if f, ok := out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		screenWidth, _, _ = term.GetSize(int(f.Fd()))
	}
	writeListWidth(out, inv, current, color, screenWidth)
}

func writeListWidth(out io.Writer, inv inventory, current TaskID, color bool, screenWidth int) {
	rows := []taskTableRow{}
	hostInfos := map[string]HostInfo{}
	home, _ := os.UserHomeDir()
	now := time.Now()
	for _, s := range inv.Shells {
		host := cmp.Or(s.Host, localInventoryHost)
		if s.HostInfo != (HostInfo{}) && !taskHiddenFromInventory(s.State) {
			if previous, ok := hostInfos[host]; ok && previous != s.HostInfo {
				// Different targets behind the same SSH name share only the name.
				hostInfos[host] = HostInfo{}
			} else {
				hostInfos[host] = s.HostInfo
			}
		}
		selected := s.SeenAt.IsZero() && current != 0 && s.Instance == current && s.State == taskActive
		directory := s.Directory
		if host == localInventoryHost && !s.Hosted {
			directory = displayHomePath(home, directory)
		}
		foreground := s.Foreground
		if selected && (foreground == "ssho" || strings.EqualFold(foreground, "ssho.exe")) {
			// Hide the listing command itself.
			foreground = ""
		}
		detail := joinTaskDetails(cmp.Or(s.ProgramLine, foreground, s.Name), directory)
		if !s.SeenAt.IsZero() {
			detail = joinTaskDetails(detail, "seen "+observationAge(s.SeenAt, now))
		}
		detail = shellListDetail(detail, s.SourceHost)
		if s.Pinned {
			retention := retentionDetail(s.Screen, s.PinUntil)
			if !s.PinUntil.IsZero() && !now.Before(s.PinUntil) {
				retention = "detach deadline passed"
			}
			detail = joinTaskDetails(retention, detail)
		}
		rows = append(rows, taskTableRow{s.Instance.String(), s.Instance.Kind().String(), host, s.State, cmp.Or(s.Stack, s.Instance).String(), detail, s.Position, selected})
	}
	for _, r := range inv.Resources {
		detail := resourceListDetail(r, home)
		if r.Kind == "tunnel" {
			detail = joinTaskDetails(r.Host, detail)
		}
		host := localInventoryHost
		if r.Peer {
			host = originHostKey
		}
		rows = append(rows, taskTableRow{r.UID.String(), r.Kind, host, taskActive, r.UID.String(), detail, 0, false})
	}
	rows = slices.DeleteFunc(rows, func(row taskTableRow) bool {
		return taskHiddenFromInventory(row.state)
	})
	sort.SliceStable(rows, func(i, j int) bool {
		if order := compareInventoryHosts(rows[i].owner, rows[j].owner); order != 0 {
			return order < 0
		}
		if rows[i].stack != rows[j].stack {
			return rows[i].stack < rows[j].stack
		}
		return rows[i].position < rows[j].position
	})
	if len(rows) == 0 {
		if len(inv.Errors) > 0 {
			return
		}
		fmt.Fprintln(out, "No tasks. Create a local shell with ssho shell.")
		return
	}
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && rows[end].owner == rows[start].owner {
			end++
		}
		if start > 0 {
			fmt.Fprintln(out)
		}
		host := rows[start].owner
		if host == "" {
			host = "unknown"
		}
		info := hostInfos[host]
		if host == localInventoryHost && inv.LocalHost != nil {
			info = *inv.LocalHost
		}
		fmt.Fprintln(out, inventoryHostTitle(host, info, color))
		if summary := inventoryHostSummary(host, info); summary != "" {
			if screenWidth > 0 {
				summary = ansi.Truncate(summary, screenWidth, "…")
			}
			fmt.Fprintln(out, termui.Render(color, termui.Muted, summary))
		}
		fmt.Fprintln(out)
		group := rows[start:end]
		padding := ""
		for i, r := range group {
			if r.current || (i > 0 && group[i-1].stack == r.stack) {
				padding = "   "
				break
			}
		}
		table := [][]termui.TableCell{{{Text: padding + "ID"}, {Text: "TYPE"}, {Text: "STATE"}, {Text: "DETAIL"}}}
		currentRow := -1
		for i, r := range group {
			cells := []termui.TableCell{
				{Text: cmp.Or(r.uid, "-"), MutedPrefix: stackMarker(group, i, padding)},
				{Text: r.kind}, taskStateCell(r.state),
				{Text: compactTaskDetail(r.detail, -1)},
			}
			if r.current {
				currentRow = len(table)
			}
			table = append(table, cells)
		}
		termui.WriteTable(out, table, screenWidth, currentRow, color)
		start = end
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, termui.Render(color, termui.Muted, "R running  ·  S waiting  ·  T detached  ·  ? unknown"))
}

func stackMarker(rows []taskTableRow, i int, padding string) string {
	r := rows[i]
	above := i > 0 && rows[i-1].stack == r.stack
	below := i+1 < len(rows) && rows[i+1].stack == r.stack
	node := "○ "
	if r.current {
		node = "● "
	}
	switch {
	case above && below:
		return "├" + node
	case above:
		return "╰" + node
	case below:
		return "╭" + node
	case r.current:
		return " " + node
	default:
		return padding
	}
}

func joinTaskDetails(first, second string) string {
	if first == "" || second == "" {
		return first + second
	}
	return first + " · " + second
}

func shellListDetail(detail, source string) string {
	if source == "" {
		return detail
	}
	return joinTaskDetails(detail, "from "+source)
}

func readOnlyDetail(detail string) string {
	if detail == "" {
		return "read-only"
	}
	return "read-only · " + detail
}

func resourceListDetail(r Resource, home string) string {
	detail := r.Detail
	if !r.Peer {
		switch r.Kind {
		case "mount":
			detail = sshio.FormatEndpoint(r.Host, r.Remote) + " -> " + r.Mountpoint
			if r.Direction == "->" {
				r.Mountpoint = ""
			}
		case "tunnel":
			detail += " " + r.Direction + " " + r.HostIP
		}
	}
	if r.Mountpoint != "" {
		if endpoint, ok := strings.CutSuffix(detail, r.Mountpoint); ok {
			detail = endpoint + displayHomePath(home, r.Mountpoint)
		}
	}
	if r.ReadOnly {
		detail = readOnlyDetail(detail)
	}
	return detail
}

func displayHomePath(home, path string) string {
	if !filepath.IsAbs(home) || !filepath.IsAbs(path) {
		return path
	}
	relative, err := filepath.Rel(home, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return path
	}
	if relative == "." {
		return "~"
	}
	return "~/" + filepath.ToSlash(relative)
}

func observationAge(seen, now time.Time) string {
	const day = 24 * time.Hour
	age := now.Sub(seen)
	var unit time.Duration
	var name string
	switch {
	case age >= day:
		unit, name = day, "day"
	case age >= time.Hour:
		unit, name = time.Hour, "hour"
	case age >= time.Minute:
		unit, name = time.Minute, "minute"
	default:
		return "just now"
	}
	count := age / unit
	if count != 1 {
		name += "s"
	}
	return fmt.Sprintf("%d %s ago", count, name)
}

func compactTaskDetail(detail string, limit int) string {
	detail = cleanText(strings.Join(strings.Fields(detail), " "))
	if detail == "" {
		return "-"
	}
	if limit < 0 {
		return detail
	}
	return ansi.Truncate(detail, limit, "…")
}

func taskStateCell(state string) termui.TableCell {
	cell := termui.TableCell{Text: taskStateCode(state)}
	switch cell.Text {
	case "R":
		cell.Color = termui.Success
	case "?":
		cell.Color = termui.Warning
	}
	return cell
}

func inventoryHostLabel(route string, info HostInfo) string {
	if route == localInventoryHost {
		return ""
	}
	if info.Address == "wsl" && info.Hostname != "" {
		return cleanText(info.Hostname)
	}
	return hostDisplayLabel(route)
}

func inventoryHostSummary(route string, info HostInfo) string {
	var parts []string
	if name := cleanText(info.Hostname); name != "" && !strings.EqualFold(name, inventoryHostLabel(route, info)) {
		parts = append(parts, name)
	}
	if platform := strings.TrimSpace(info.OS + " " + info.Arch); platform != "" {
		parts = append(parts, cleanText(platform))
	}
	if info.Uptime != "" {
		parts = append(parts, "up "+cleanText(info.Uptime))
	}
	return strings.Join(parts, " · ")
}

func inventoryHostTitle(route string, info HostInfo, color bool) string {
	title := "HOST"
	if label := inventoryHostLabel(route, info); label != "" {
		title += "  " + label
		address := ""
		if info.Address != "" {
			address = info.Address
			if info.Port != "" && info.Port != "22" {
				address = net.JoinHostPort(address, info.Port)
			} else if strings.Contains(address, ":") {
				address = "[" + address + "]"
			}
			if info.User != "" {
				address = info.User + "@" + address
			}
		}
		if address != "" {
			title += "  " + cleanText(address)
		}
	}
	return termui.Render(color, termui.Accent, title)
}
