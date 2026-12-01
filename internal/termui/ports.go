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

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	"github.com/jay-waves/sshore/internal/ports"
)

const portColumns = "%-5s  %-6s  %-*s  %-7s  %s"

func portLabel(listener ports.Listener, addressWidth int) string {
	pid := ""
	if listener.PID > 0 {
		pid = strconv.FormatInt(int64(listener.PID), 10)
	}
	return fmt.Sprintf(portColumns, strings.ToUpper(listener.Protocol), strconv.FormatUint(uint64(listener.Port), 10), addressWidth, listener.Address, pid, listener.Process)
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

func PickPorts(host, peer string, limit int, load func(context.Context, string) (ports.ListenerSnapshot, error)) (selected PortSelection, err error) {
	err = RunLocalConsole(func(console *LocalConsole) error {
		selected, err = console.pickPorts(host, peer, limit, load)
		return err
	})
	return selected, err
}

func (c *LocalConsole) pickPorts(host, peer string, limit int, load func(context.Context, string) (ports.ListenerSnapshot, error)) (selected PortSelection, err error) {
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
	var byProcess bool
	protocol := "tcp"
	var query string
	visible := make([]ports.Listener, 0, len(listeners.Rows))
	move := func(delta int) {
		index = max(0, min(index+delta, len(visible)-1))
	}
	var addressWidth int
	filter := func() {
		addressWidth = len("Address")
		visible = visible[:0]
		needle := strings.ToLower(query)
		for _, row := range listeners.Rows {
			if row.Protocol == protocol && (needle == "" || strings.Contains(strings.ToLower(portLabel(row, 0)), needle)) {
				visible = append(visible, row)
				addressWidth = max(addressWidth, len(row.Address))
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
	var status string
	escape := func() {
		status = ""
		if len(selected.Ports) != 0 {
			selected = PortSelection{}
		} else if len(query) > 0 {
			previous := selectedRow()
			query = ""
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
	draw := func(editing bool) error {
		w, h := size.width, size.height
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
		}, Render(color, Muted, "  ·  "))

		lines := []string{header}
		if len(selected.Ports) > 0 && host == selected.Target {
			numbers := make([]string, len(selected.Ports))
			for i, port := range selected.Ports {
				numbers[i] = strconv.FormatUint(uint64(port), 10)
			}
			preview := fmt.Sprintf("%s → %s  ·  %s %s", CleanText(selected.Source), CleanText(host), strings.ToUpper(selected.Protocol), strings.Join(numbers, ", "))
			lines = append(lines, strings.Split(ansi.Wordwrap(preview, max(1, w-1), ""), "\n")...)
		}
		if !editing && len(query) > 0 {
			label := "Filter: " + CleanText(query)
			if len(selected.Ports) == 0 {
				label += "  ·  Esc Clear filter"
			}
			lines = append(lines, Render(color, Info, label))
		}
		columns := fmt.Sprintf(portColumns, "Proto", "Port", addressWidth, "Address", "PID", "Process")
		lines = append(lines, Render(color, Muted, " "+columns))
		bottom := h - 1
		if editing {
			bottom--
		}
		page := max(1, bottom-len(lines))
		first := max(0, index-page+1)
		for i := first; i < min(len(visible), first+page); i++ {
			row := CleanText(portLabel(visible[i], addressWidth))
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
			if len(query) > 0 {
				message = "No matches"
			}
			lines = append(lines, Render(color, Muted, " "+message))
		}
		hint := "j/k Move"
		if peer != "" {
			hint = "Space Mark  Tab Switch  " + hint
		}
		protocolHint := "u UDP"
		if protocol == "udp" {
			protocolHint = "t TCP"
		}
		sortOrder := "port"
		if byProcess {
			sortOrder = "process"
		}
		hint += "  " + protocolHint + "  s Sort(" + sortOrder + ")  / Filter  r Refresh  y Copy address  q Quit"

		if n := len(selected.Ports); n > 0 {
			action := "Tab Choose destination"
			if host != selected.Source {
				action = "f Forward here  Tab Back"
			}
			hint = fmt.Sprintf("%s  Esc Clear marks  ·  %d %s marked", action, n, strings.ToUpper(selected.Protocol))
		}
		if editing {
			hint = "Enter Apply filter  Esc Cancel  Ctrl+U Clear"
		} else if status != "" {
			hint = Render(color, Info, status)
		} else {
			hint = shortcutLine(color, hint)
		}
		for len(lines) < bottom {
			lines = append(lines, "")
		}
		lines = append(lines, hint)
		for i := range lines {
			lines[i] = ansi.Truncate(lines[i], w-1, "…")
		}
		return screen.paint(terminal.out, w, lines)
	}
	for {
		if err := draw(false); err != nil {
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
				if event.pasted {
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
					next, loadErr := load(ctx, nextHost)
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
						views[host] = view{protocol, query, previous}
						host, peer = peer, host
						v := views[host]
						protocol, query, previous = cmp.Or(v.protocol, "tcp"), v.query, v.focus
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
					previous, focus := query, selectedRow()
					if err := draw(true); err != nil {
						return PortSelection{}, err
					}
					preview := func(draft string, key rune) error {
						switch {
						case draft != query:
							query = draft
							filter()
						case key == readline.CharNext:
							move(1)
						case key == readline.CharPrev:
							move(-1)
						default:
							return nil
						}
						return draw(true)
					}
					line, err := readPickerLine(ctx, terminal.out, terminal.input, &decoder, '/', query, nil, preview)
					if errors.Is(err, readline.ErrInterrupt) {
						query = previous
						rebuild(focus)
					} else if err != nil {
						return PortSelection{}, err
					} else {
						query = line
					}
					screen.rows = nil
				case 'q', 3:
					return PortSelection{}, context.Canceled
				case 'j', keyDown:
					move(1)
				case 'k', keyUp:
					move(-1)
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
					move(1)
				case 'f':
					if peer == "" && host == "here" {
						status = "Use sshore lp HOST to choose a forwarding destination"
					} else if peer == "" {
						status = "Run sshore lp without a host inside the attached shell to forward ports"
					}
					if len(selected.Ports) > 0 && host == selected.Target {
						return selected, nil
					}
				}
			}
		}
	}
}
