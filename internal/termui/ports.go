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

func (c *LocalConsole) pickPorts(host, peer string, limit int, load func(context.Context, string) (ports.ListenerSnapshot, error)) (selection PortSelection, err error) {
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
	defer func() { err = errors.Join(err, terminal.close()) }()
	var decoder keyDecoder
	var screen listScreen
	v := portView{host: host, peer: peer, hosts: [2]string{host, peer}, listeners: listeners, protocol: "tcp"}
	v.filter()
	type savedView struct {
		protocol, query string
		focus           ports.Listener
	}
	views := make(map[string]savedView)
	size, resized := watchScreenSize(ctx)
	color := ColorEnabled(os.Stdout)
	draw := func(editing bool) error {
		return screen.paint(terminal.out, size.width, v.rows(size, color, editing))
	}
	for {
		if err := draw(false); err != nil {
			return PortSelection{}, err
		}
		select {
		case size = <-resized:
		case <-decoder.escape:
			decoder.finishEscape()
			v.escape()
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
				v.status = ""
				switch r {
				case 0x1b:
					v.escape()
				case 'r', '\t':
					nextHost := v.host
					if r == '\t' {
						if v.peer == "" {
							continue
						}
						nextHost = v.peer
					}
					previous := v.selectedRow()
					var next ports.ListenerSnapshot
					loadErr, err := terminal.suspend(ctx, c, func() error {
						next, err = load(ctx, nextHost)
						return err
					})
					if err != nil {
						return PortSelection{}, err
					}
					screen = listScreen{}
					if loadErr != nil {
						v.status = "Could not load ports. " + CleanText(loadErr.Error())
						break keys
					}
					if r == '\t' {
						views[v.host] = savedView{v.protocol, v.query, previous}
						v.host, v.peer = v.peer, v.host
						saved := views[v.host]
						v.protocol, v.query, previous = cmp.Or(saved.protocol, "tcp"), saved.query, saved.focus
					} else {
						v.status = "Ports refreshed"
					}
					v.listeners = next
					v.rebuild(previous)
				case 't', 'u':
					v.protocol = "tcp"
					if r == 'u' {
						v.protocol = "udp"
					}
					v.rebuild(v.selectedRow())
				case 's':
					v.byProcess = !v.byProcess
					v.rebuild(v.selectedRow())
				case 'y':
					if len(v.visible) > 0 {
						row := v.visible[v.index]
						address := net.JoinHostPort(row.Address, strconv.FormatUint(uint64(row.Port), 10))
						if err := copyToClipboard(terminal.out, address); err != nil {
							return PortSelection{}, err
						}
						v.status = "Copied address " + address
					}
				case '/':
					previous, focus := v.query, v.selectedRow()
					if err := draw(true); err != nil {
						return PortSelection{}, err
					}
					preview := func(draft string, key rune) error {
						switch {
						case draft != v.query:
							v.query = draft
							v.filter()
						case key == readline.CharNext:
							v.move(1)
						case key == readline.CharPrev:
							v.move(-1)
						default:
							return nil
						}
						return draw(true)
					}
					line, err := readPickerLine(ctx, terminal.out, terminal.input, &decoder, '/', v.query, nil, preview)
					if errors.Is(err, readline.ErrInterrupt) {
						v.query = previous
						v.rebuild(focus)
					} else if err != nil {
						return PortSelection{}, err
					} else {
						v.query = line
					}
					screen.rows = nil
				case 'q', 3:
					return PortSelection{}, context.Canceled
				case 'j', keyDown:
					v.move(1)
				case 'k', keyUp:
					v.move(-1)
				case ' ':
					if v.peer == "" || len(v.visible) == 0 {
						continue
					}
					if len(v.selected.Ports) > 0 && (v.host != v.selected.Source || v.protocol != v.selected.Protocol) {
						v.status = "Mark ports on one machine using one protocol. Esc clears marks."
						continue
					}
					port := v.selectedRow().Port
					if i := slices.Index(v.selected.Ports, port); i >= 0 {
						v.selected.Ports = slices.Delete(v.selected.Ports, i, i+1)
					} else {
						if len(v.selected.Ports) == limit {
							v.status = fmt.Sprintf("At most %d ports per forward", limit)
							continue
						}
						v.selected.Source, v.selected.Target, v.selected.Protocol = v.host, v.peer, v.protocol
						v.selected.Ports = append(v.selected.Ports, port)
					}
					v.move(1)
				case 'f':
					if v.peer == "" && v.host == "here" {
						v.status = "Use sshore lp HOST to choose a forwarding destination"
					} else if v.peer == "" {
						v.status = "Run sshore lp without a host inside the attached shell to forward ports"
					}
					if len(v.selected.Ports) > 0 && v.host == v.selected.Target {
						return v.selected, nil
					}
				}
			}
		}
	}
}

type portView struct {
	host, peer              string
	hosts                   [2]string
	listeners               ports.ListenerSnapshot
	protocol, query, status string
	byProcess               bool
	visible                 []ports.Listener
	index, addressWidth     int
	selected                PortSelection
}

func (v *portView) move(delta int) {
	v.index = max(0, min(v.index+delta, len(v.visible)-1))
}

func (v *portView) filter() {
	v.addressWidth = len("Address")
	v.visible = v.visible[:0]
	needle := strings.ToLower(v.query)
	for _, row := range v.listeners.Rows {
		if row.Protocol == v.protocol && (needle == "" || strings.Contains(strings.ToLower(portLabel(row, 0)), needle)) {
			v.visible = append(v.visible, row)
			v.addressWidth = max(v.addressWidth, len(row.Address))
		}
	}
	if v.byProcess {
		slices.SortStableFunc(v.visible, comparePortProcess)
	}
	v.index = 0
}

func (v *portView) selectedRow() ports.Listener {
	if len(v.visible) == 0 {
		return ports.Listener{}
	}
	return v.visible[v.index]
}

// Preserve focus when the rows are reordered or refreshed.
func (v *portView) rebuild(previous ports.Listener) {
	v.filter()
	if i := slices.IndexFunc(v.visible, func(row ports.Listener) bool {
		return row.Address == previous.Address && row.Port == previous.Port && row.Protocol == previous.Protocol
	}); i >= 0 {
		v.index = i
	}
}

func (v *portView) escape() {
	v.status = ""
	if len(v.selected.Ports) != 0 {
		v.selected = PortSelection{}
	} else if len(v.query) > 0 {
		previous := v.selectedRow()
		v.query = ""
		v.rebuild(previous)
	}
}

func (v *portView) rows(size screenSize, color, editing bool) []string {
	w, h := size.width, size.height
	privilege := "Non-admin"
	if v.listeners.Admin {
		privilege = "Admin"
	}
	machine := Render(color, Accent, CleanText(v.host))
	if v.peer != "" {
		machine = machineTabs(color, v.hosts, v.host)
	}
	header := strings.Join([]string{
		Render(color, Heading, strings.ToUpper(v.protocol)+" ports"),
		machine,
		Render(color, Heading, privilege),
	}, Render(color, Muted, "  ·  "))

	lines := []string{header}
	if len(v.selected.Ports) > 0 && v.host == v.selected.Target {
		numbers := make([]string, len(v.selected.Ports))
		for i, port := range v.selected.Ports {
			numbers[i] = strconv.FormatUint(uint64(port), 10)
		}
		preview := fmt.Sprintf("%s → %s  ·  %s %s", CleanText(v.selected.Source), CleanText(v.host), strings.ToUpper(v.selected.Protocol), strings.Join(numbers, ", "))
		lines = append(lines, strings.Split(ansi.Wordwrap(preview, max(1, w-1), ""), "\n")...)
	}
	if !editing && len(v.query) > 0 {
		label := "Filter: " + CleanText(v.query)
		if len(v.selected.Ports) == 0 {
			label += "  ·  Esc Clear filter"
		}
		lines = append(lines, Render(color, Info, label))
	}
	columns := fmt.Sprintf(portColumns, "Proto", "Port", v.addressWidth, "Address", "PID", "Process")
	lines = append(lines, Render(color, Muted, " "+columns))
	bottom := h - 1
	if editing {
		bottom--
	}
	page := max(1, bottom-len(lines))
	first := max(0, v.index-page+1)
	for i := first; i < min(len(v.visible), first+page); i++ {
		row := CleanText(portLabel(v.visible[i], v.addressWidth))
		if i == v.index {
			row = highlight.Styled(row)
		}
		margin := " "
		if v.selected.Source == v.host && v.selected.Protocol == v.protocol && slices.Contains(v.selected.Ports, v.visible[i].Port) {
			margin = Render(color, Accent, "▌")
		}
		lines = append(lines, margin+row)
	}
	if len(v.visible) == 0 {
		message := "No listeners"
		if len(v.query) > 0 {
			message = "No matches"
		}
		lines = append(lines, Render(color, Muted, " "+message))
	}
	for len(lines) < bottom {
		lines = append(lines, "")
	}
	lines = append(lines, v.hint(color, editing))
	for i := range lines {
		lines[i] = ansi.Truncate(lines[i], w-1, "…")
	}
	return lines
}

func (v *portView) hint(color, editing bool) string {
	if editing {
		return "Enter Apply filter  Esc Cancel  Ctrl+U Clear"
	}
	if v.status != "" {
		return Render(color, Info, v.status)
	}
	if n := len(v.selected.Ports); n > 0 {
		action := "Tab Choose destination"
		if v.host != v.selected.Source {
			action = "f Forward here  Tab Back"
		}
		return shortcutLine(color, fmt.Sprintf("%s  Esc Clear marks  ·  %d %s marked", action, n, strings.ToUpper(v.selected.Protocol)))
	}
	hint := "j/k Move"
	if v.peer != "" {
		hint = "Space Mark  Tab Switch  " + hint
	}
	protocolHint := "u UDP"
	if v.protocol == "udp" {
		protocolHint = "t TCP"
	}
	sortOrder := "port"
	if v.byProcess {
		sortOrder = "process"
	}
	hint += "  " + protocolHint + "  s Sort(" + sortOrder + ")  / Filter  r Refresh  y Copy address  q Quit"

	return shortcutLine(color, hint)
}
