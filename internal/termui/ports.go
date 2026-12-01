package termui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/jay-waves/sshore/internal/ports"
)

func portLabel(listener ports.Listener) string {
	owner := listener.Process
	if listener.PID > 0 {
		owner = fmt.Sprintf("%s (%d)", cmp.Or(owner, "PID"), listener.PID)
	}
	return fmt.Sprintf("%-5s  %-6d  %-15s  %s", strings.ToUpper(listener.Protocol), listener.Port, listener.Address, owner)
}

func comparePortProcess(a, b ports.Listener) int {
	if (a.Process == "") != (b.Process == "") {
		if a.Process == "" {
			return 1
		}
		return -1
	}
	return cmp.Compare(strings.ToLower(a.Process), strings.ToLower(b.Process))
}

// PortSelection mirrors ports from one machine onto the other.
type PortSelection struct {
	Source, Target, Protocol string
	Ports                    []uint32
}

func (c *LocalConsole) PickPorts(host, peer string, limit int, load func(context.Context, string) (ports.ListenerSnapshot, error)) (selected PortSelection, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listeners, err := load(ctx, host)
	if err != nil {
		return PortSelection{}, err
	}
	terminal, err := openPickerTerminal(ctx)
	if err != nil {
		return PortSelection{}, err
	}
	defer func() {
		if terminal.close != nil {
			err = errors.Join(err, terminal.close())
		}
	}()
	var decoder keyDecoder
	var screen listScreen
	index := 0
	size, resized := watchScreenSize(ctx)
	var filtering, byProcess bool
	protocol := "tcp"
	var query []rune
	visible := make([]ports.Listener, 0, len(listeners.Rows))
	filter := func() {
		visible = visible[:0]
		needle := strings.ToLower(string(query))
		for _, row := range listeners.Rows {
			if row.Protocol == protocol && (needle == "" || strings.Contains(strings.ToLower(portLabel(row)), needle)) {
				visible = append(visible, row)
			}
		}
		if byProcess {
			slices.SortStableFunc(visible, comparePortProcess)
		}
		index = 0
	}
	// Keep the same address and protocol when the rows are reordered or refreshed.
	selectedRow := func() ports.Listener {
		if len(visible) == 0 {
			return ports.Listener{}
		}
		return visible[index]
	}
	rebuild := func(previous ports.Listener) {
		filter()
		if i := slices.IndexFunc(visible, func(row ports.Listener) bool {
			return row.Address == previous.Address && row.Port == previous.Port && row.Protocol == previous.Protocol
		}); i >= 0 {
			index = i
		}
	}
	filter()
	var status, savedQuery string
	var savedFocus ports.Listener
	escape := func() {
		status = ""
		if filtering {
			filtering = false
			query = []rune(savedQuery)
			rebuild(savedFocus)
		} else if len(selected.Ports) != 0 {
			selected = PortSelection{}
		} else if len(query) > 0 {
			previous := selectedRow()
			query = nil
			rebuild(previous)
		}
	}
	type view struct {
		protocol, query string
		focus           ports.Listener
	}
	views := make(map[string]view)
	hosts := [2]string{host, peer}
	color := ColorEnabled(os.Stdout)
	for {
		w, h := size.width, size.height
		sortLabel := "By port"
		if byProcess {
			sortLabel = "By process"
		}
		privilege := "Non-admin"
		if listeners.Admin {
			privilege = "Admin"
		}
		machine := Render(color, Accent, CleanText(host))
		if peer != "" {
			machine = machineTabs(color, hosts, host)
		}
		header := strings.Join([]string{
			Render(color, Heading, strings.ToUpper(protocol)+" ports"),
			machine,
			Render(color, Heading, privilege),
			Render(color, Muted, sortLabel),
		}, Render(color, Muted, "  ·  "))
		if host == "origin" {
			header = machine
		}
		lines := []string{header}
		if len(selected.Ports) > 0 && host == selected.Target {
			numbers := make([]string, len(selected.Ports))
			for i, port := range selected.Ports {
				numbers[i] = strconv.FormatUint(uint64(port), 10)
			}
			preview := fmt.Sprintf("%s → %s  ·  %s %s", CleanText(selected.Source), CleanText(host), strings.ToUpper(selected.Protocol), strings.Join(numbers, ", "))
			lines = append(lines, strings.Split(ansi.Wordwrap(preview, max(1, w-1), ""), "\n")...)
		}
		if !filtering && len(query) > 0 {
			label := "Filter: " + string(query)
			if len(selected.Ports) == 0 {
				label += "  ·  Esc Clear filter"
			}
			lines = append(lines, Render(color, Info, label))
		}
		lines = append(lines, Render(color, Muted, " Proto  Port    Address          Process"))
		page := max(1, h-len(lines)-1)
		first := max(0, index-page+1)
		for i := first; i < min(len(visible), first+page); i++ {
			row := CleanText(portLabel(visible[i]))
			if i == index {
				row = "\x1b[7m" + row + "\x1b[0m"
			}
			margin := " "
			if selected.Source == host && selected.Protocol == protocol && slices.Contains(selected.Ports, visible[i].Port) {
				margin = Render(color, Accent, "▌")
			}
			lines = append(lines, margin+row)
		}
		if len(visible) == 0 {
			message := "No listeners"
			if host == "origin" {
				message = "Attached client (forward destination)"
			} else if len(query) > 0 {
				message = "No matches"
			}
			lines = append(lines, Render(color, Muted, " "+message))
		}
		hint := "j/k Move"
		if peer != "" {
			hint = "Space Mark  Tab Switch  " + hint
		}
		hint += "  t TCP  u UDP  / Filter  r Refresh  s Sort  y Copy address  q Quit"
		if host == "origin" {
			hint = "Tab Back  q Quit"
		}
		if n := len(selected.Ports); n > 0 {
			action := "Tab Choose destination"
			if host != selected.Source {
				action = "f Forward here  Tab Back"
			}
			hint = fmt.Sprintf("%s  Esc Clear marks  ·  %d %s marked", action, n, strings.ToUpper(selected.Protocol))
		}
		cursorColumn := 0
		if filtering {
			prompt := "/" + string(query)
			if n := ansi.StringWidth(prompt); n > w-2 {
				prompt = ansi.TruncateLeft(prompt, n-w+3, "…")
			}
			cursorColumn = ansi.StringWidth(prompt) + 1
			hint = prompt + "  ·  Enter Apply filter  Esc Cancel  Ctrl+U Clear"
		} else if status != "" {
			hint = Render(color, Info, status)
		} else {
			hint = shortcutLine(color, hint)
		}
		for len(lines) < h-1 {
			lines = append(lines, "")
		}
		lines = append(lines, hint)
		for i := range lines {
			lines[i] = ansi.Truncate(lines[i], w-1, "…")
		}
		if err := screen.paint(terminal.out, w, lines, cursorColumn); err != nil {
			return PortSelection{}, err
		}
		select {
		case size = <-resized:
		case <-decoder.escape:
			decoder.finishEscape()
			escape()
		case input := <-terminal.input:
			if input.Err != nil {
				return PortSelection{}, input.Err
			}
		keys:
			for event := range decoder.feed(input.Data) {
				r := event.value
				// Pasted text belongs only to the filter, never to command handling.
				if event.pasted && (!filtering || !unicode.IsPrint(r)) {
					continue
				}
				if filtering && r != keyUp && r != keyDown {
					switch r {
					case 0x1b:
						escape()
						continue
					case 3:
						return PortSelection{}, context.Canceled
					case '\n':
						filtering = false
						continue
					case 21: // Ctrl+U clears the draft.
						query = nil
					case '\b':
						if len(query) > 0 {
							query = query[:len(query)-1]
						}
					default:
						if unicode.IsPrint(r) && len(query) < 128 {
							query = append(query, r)
						}
					}
					filter()
					continue
				}
				status = ""
				switch r {
				case 0x1b:
					escape()
				case 'r', '\t':
					nextHost := host
					if r == '\t' {
						if peer == "" {
							continue
						}
						nextHost = peer
					}
					previous := selectedRow()
					closeErr := terminal.close()
					terminal = pickerTerminal{}
					if err := errors.Join(closeErr, c.Close()); err != nil {
						return PortSelection{}, err
					}
					var next ports.ListenerSnapshot
					var loadErr error
					if nextHost != "origin" {
						next, loadErr = load(ctx, nextHost)
					}
					if err := c.open(); err != nil {
						return PortSelection{}, errors.Join(loadErr, err)
					}
					var err error
					terminal, err = openPickerTerminal(ctx)
					if err != nil {
						return PortSelection{}, errors.Join(loadErr, err)
					}
					screen = listScreen{}
					if loadErr != nil {
						status = "Could not load ports. " + CleanText(loadErr.Error())
						break keys
					}
					if r == '\t' {
						views[host] = view{protocol, string(query), previous}
						host, peer = peer, host
						v := views[host]
						protocol, query, previous = cmp.Or(v.protocol, "tcp"), []rune(v.query), v.focus
					} else {
						status = "Ports refreshed"
					}
					listeners = next
					rebuild(previous)
				case 't', 'u':
					protocol = "tcp"
					if r == 'u' {
						protocol = "udp"
					}
					rebuild(selectedRow())
				case 's':
					byProcess = !byProcess
					rebuild(selectedRow())
				case 'y':
					if len(visible) > 0 {
						row := visible[index]
						address := net.JoinHostPort(row.Address, strconv.FormatUint(uint64(row.Port), 10))
						if err := copyToClipboard(terminal.out, address); err != nil {
							return PortSelection{}, err
						}
						status = "Copied address " + address
					}
				case '/':
					if host == "origin" {
						continue
					}
					savedQuery, savedFocus = string(query), selectedRow()
					filtering = true
				case 'q', 3:
					return PortSelection{}, context.Canceled
				case 'j', keyDown:
					index = min(max(0, len(visible)-1), index+1)
				case 'k', keyUp:
					index = max(0, index-1)
				case ' ':
					if peer == "" || len(visible) == 0 {
						continue
					}
					if len(selected.Ports) > 0 && (host != selected.Source || protocol != selected.Protocol) {
						status = "Mark ports on one machine using one protocol. Esc clears marks."
						continue
					}
					port := selectedRow().Port
					if i := slices.Index(selected.Ports, port); i >= 0 {
						selected.Ports = slices.Delete(selected.Ports, i, i+1)
					} else {
						if len(selected.Ports) == limit {
							status = fmt.Sprintf("At most %d ports per forward", limit)
							continue
						}
						selected.Source, selected.Target, selected.Protocol = host, peer, protocol
						selected.Ports = append(selected.Ports, port)
					}
					index = min(len(visible)-1, index+1)
				case 'f':
					if peer == "" && host == "here" {
						status = "Use sshore lp HOST to choose a forwarding destination"
					}
					if len(selected.Ports) > 0 && host == selected.Target {
						return selected, nil
					}
				}
			}
		}
	}
}
