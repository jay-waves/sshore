package termui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/archivefs"
	"github.com/jay-waves/sshore/internal/files/dirlist"
	"github.com/jay-waves/sshore/internal/shell"
)

func LocalFileSelection(dir, title string, directory bool) LFOptions {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return LFOptions{
		Dir: dir, Title: title, Host: LocalFileHost(), Directory: directory, LocalFiles: true,
		Join: func(dir, name string) string { return filepath.Join(dir, name) }, Parent: filepath.Dir,
		ReadDir: func(_ context.Context, name string) ([]dirlist.Entry, error) {
			return dirlist.FromDirEntries(os.ReadDir(name))
		},
	}
}

func LocalFileHost() string {
	if host, _ := os.Hostname(); host != "" {
		return host + " (here)"
	}
	return "here"
}

// LFOptions supplies path operations and directory listings for a picker.
type LFOptions struct {
	OpenArchive files.OpenReadFile
	archive     *lfArchive
	reveal      string
	notice      string

	Dir        string
	Directory  bool
	ReadDir    func(context.Context, string) ([]dirlist.Entry, error)
	ReadPair   func(ctx context.Context, current, parent string) (currentEntries []dirlist.Entry, currentErr error, parentEntries []dirlist.Entry, parentErr error)
	Join       func(string, string) string
	Parent     func(string) string
	Title      string
	Host       string
	LocalFiles bool // The listed paths belong to this process's filesystem.
	browse     *browseSession
	Lstat      func(string) (os.FileInfo, error)
	Mkdir      func(string, os.FileMode) error
	Rename     func(string, string) error
	Input      <-chan KeyInput
	Output     io.Writer
	console    *LocalConsole
}

type lfResult struct {
	path    string
	entries []dirlist.Entry
	err     error
}

type lfCacheEntry struct {
	entries []dirlist.Entry
	expires time.Time
	byTime  bool
}

type lfPane struct {
	entries []dirlist.Entry
	err     error
	loading bool
}

// PickLF presents parent, current and child directory lists. q and Ctrl-C
// return context.Canceled. ReadDir must honor its context for prompt cleanup.
func PickLF(ctx context.Context, options LFOptions) (selected string, err error) {
	if options.ReadDir == nil || options.Join == nil || options.Parent == nil || options.Dir == "" {
		return "", errors.New("picker requires a directory, path operations and a directory reader")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	input := options.Input
	var out io.Writer
	var startTerminal func() error
	var stopTerminal func() error
	if input != nil {
		if options.Output == nil {
			return "", errors.New("embedded picker requires an output writer")
		}
		out = options.Output
		defer func() {
			_, e := fmt.Fprint(out, "\x1b[?2004l\x1b[0m\x1b[?25h")
			err = errors.Join(err, e)
		}()
		if _, err := fmt.Fprint(out, "\x1b[?2004h"); err != nil {
			return "", err
		}
	} else {
		if options.console == nil {
			return "", errors.New("picker requires a local console or an input stream")
		}
		startTerminal = func() error {
			terminal, err := openPickerTerminal(ctx)
			if err != nil {
				return err
			}
			out, input = terminal.out, terminal.input
			stopTerminal = func() error { stopTerminal = nil; return terminal.close() }
			return nil
		}
		if err := startTerminal(); err != nil {
			return "", err
		}
		defer func() {
			if stopTerminal != nil {
				err = errors.Join(err, stopTerminal())
			}
		}()
	}
	results := make(chan lfResult, 16)
	var panes [3]lfPane
	var paths [3]string
	current, index := options.Dir, 0
	reveal := options.reveal
	var validationErr error
	byTime := options.browse != nil && options.browse.sortTime
	readLocalTimes := options.LocalFiles && byTime
	if readLocalTimes {
		options.ReadDir = func(_ context.Context, dir string) ([]dirlist.Entry, error) {
			return dirlist.WithModTimes(os.ReadDir(dir))
		}
	}
	cache := make(map[string]lfCacheEntry)
	inflight := make(map[string]bool)
	var hover <-chan time.Time
	send := func(dir string, entries []dirlist.Entry, err error) {
		select {
		case results <- lfResult{dir, entries, err}:
		case <-ctx.Done():
		}
	}
	cached := func(dir string) (lfCacheEntry, bool) {
		item, ok := cache[dir]
		if !ok || !time.Now().Before(item.expires) {
			return item, false
		}
		if item.byTime != byTime {
			sortLFEntries(item.entries, byTime)
			item.byTime = byTime
			cache[dir] = item
		}
		return item, true
	}
	load := func(pane int, dir string) {
		paths[pane] = dir
		if item, ok := cached(dir); ok {
			panes[pane] = lfPane{entries: item.entries}
			return
		}
		panes[pane] = lfPane{loading: true}
		if inflight[dir] {
			return
		}
		inflight[dir] = true
		go func() {
			entries, e := options.ReadDir(ctx, dir)
			send(dir, entries, e)
		}()
	}
	child := func() {
		paths[2] = ""
		panes[2] = lfPane{}
		hover = nil
		if index < len(panes[1].entries) && panes[1].entries[index].IsDir && panes[1].entries[index].Name != "." {
			paths[2] = options.Join(current, panes[1].entries[index].Name)
			panes[2].loading = true
			hover = time.After(100 * time.Millisecond)
		}
	}
	updateCursor := func() {
		if (options.Directory || options.browse != nil) && panes[1].err == nil {
			panes[1].entries = append([]dirlist.Entry{{Name: ".", IsDir: true}}, panes[1].entries...)
		}
		index = min(index, max(0, len(panes[1].entries)-1))
		if reveal != "" {
			for i, entry := range panes[1].entries {
				if options.Join(current, entry.Name) == reveal {
					index = i
					break
				}
			}
			reveal = ""
		}
		child()
	}
	refresh := func() {
		hover = nil
		paths = [3]string{}
		validationErr = nil
		panes = [3]lfPane{}
		parent := options.Parent(current)
		_, haveCurrent := cached(current)
		_, haveParent := cached(parent)
		if options.ReadPair != nil && parent != "" && parent != current &&
			!haveCurrent && !haveParent && !inflight[current] && !inflight[parent] {
			dir := current
			paths[0], paths[1] = parent, dir
			panes[0].loading, panes[1].loading = true, true
			inflight[parent], inflight[dir] = true, true
			go func() {
				entries, err, siblings, parentErr := options.ReadPair(ctx, dir, parent)
				send(dir, entries, err)
				send(parent, siblings, parentErr)
			}()
			return
		}
		load(1, current)
		if parent != current {
			load(0, parent)
		}
		if !panes[1].loading {
			updateCursor()
		}
	}
	refresh()
	color := ColorEnabled(os.Stdout)
	var decoder keyDecoder
	var awaitingG bool
	var inputMode rune
	var query []rune
	appendQuery := func(r rune) {
		if unicode.IsPrint(r) && len(query) < 1024 {
			query = append(query, r)
		}
	}
	var searchPattern string
	searchDirection := 1
	search := func(direction int) {
		next, ok := lfSearch(panes[1].entries, index, searchPattern, direction)
		if !ok {
			validationErr = fmt.Errorf("No match for %q", searchPattern)
			return
		}
		validationErr = nil
		index = next
		child()
	}
	move := func(next int) {
		next = max(0, min(next, len(panes[1].entries)-1))
		if next != index {
			index = next
			child()
		}
	}
	display := lfScreen{notice: options.notice}
	runFileAction := func(action string, run func() error) error {
		if err := stopTerminal(); err != nil {
			return err
		}
		if err := options.console.Close(); err != nil {
			return err
		}
		runErr := run()
		if err := options.console.open(); err != nil {
			return errors.Join(runErr, err)
		}
		if err := startTerminal(); err != nil {
			return errors.Join(runErr, err)
		}
		decoder = keyDecoder{}
		display.rows = nil
		validationErr = nil
		if runErr != nil {
			validationErr = fmt.Errorf("%s: %w", action, runErr)
		}
		return nil
	}
	escape := func() {
		if inputMode == 0 && options.browse != nil {
			options.browse.clearMarks()
		}
		inputMode, awaitingG = 0, false
		validationErr, display.notice = nil, ""
	}
	size, resized := watchScreenSize(ctx)
	for {
		parentIndex := -1
		for i, entry := range panes[0].entries {
			if options.Join(paths[0], entry.Name) == current {
				parentIndex = i
				break
			}
		}
		prompt := ""
		if inputMode != 0 {
			prompt = string(inputMode) + string(query)
		}
		if err := display.draw(out, options, current, panes, parentIndex, index, size.width, size.height, validationErr, color, prompt); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-decoder.escape:
			decoder.finishEscape()
			escape()
		case size = <-resized:
		case <-hover:
			hover = nil
			if paths[2] != "" {
				load(2, paths[2])
			}
		case result := <-results:
			delete(inflight, result.path)
			if result.err == nil {
				result.entries = slices.Clone(result.entries)
				sortLFEntries(result.entries, byTime)
				// Keep a small per-picker cache; expired entries refresh on next use.
				if len(cache) >= 64 {
					var oldest string
					var expiry time.Time
					for path, item := range cache {
						if oldest == "" || item.expires.Before(expiry) {
							oldest, expiry = path, item.expires
						}
					}
					delete(cache, oldest)
				}
				cache[result.path] = lfCacheEntry{result.entries, time.Now().Add(2 * time.Second), byTime}
			}
			for pane, path := range paths {
				if path != result.path || path == "" {
					continue
				}
				// A hovered preview must wait for the debounce before displaying.
				if pane == 2 && hover != nil {
					continue
				}
				panes[pane] = lfPane{entries: result.entries, err: result.err}
				if pane == 1 {
					updateCursor()
				}
			}
		case event, ok := <-input:
			if !ok {
				return "", io.EOF
			}
			if event.Err != nil {
				return "", event.Err
			}
			for event := range decoder.feed(event.Data) {
				key := event.value
				if event.pasted {
					awaitingG = false
					if inputMode != 0 {
						appendQuery(key)
					}
					continue
				}
				if key == 0x1b {
					escape()
					continue
				}
				if inputMode != 0 {
					switch key {
					case 21:
						query = query[:0]
					case 3:
						return "", context.Canceled
					case '\b':
						if len(query) > 0 {
							query = query[:len(query)-1]
						}
					case '\n':
						if len(query) > 0 {
							searchPattern = string(query)
							searchDirection = 1
							if inputMode == '?' {
								searchDirection = -1
							}
							search(searchDirection)
						}
						inputMode = 0
					default:
						appendQuery(key)
					}
					continue
				}
				goToTop := key == 'g' && awaitingG
				awaitingG = key == 'g' && !goToTop
				display.notice = ""
				switch key {
				case 'y':
					if options.browse == nil {
						continue
					}
					path := options.displayPath(current)
					if err := copyToClipboard(out, path); err != nil {
						return "", err
					}
					validationErr = nil
					display.notice = path + " (copied)"
				case 'r':
					if options.browse == nil {
						continue
					}
					options.browse.dir, options.browse.event, options.browse.focus = current, 'r', reveal
					if index < len(panes[1].entries) {
						options.browse.focus = options.Join(current, panes[1].entries[index].Name)
					}
					return "", nil
				case ':':
					if options.browse == nil {
						continue
					}
					line, err := readLFCommand(ctx, out, input, &decoder, size.height, panes[1].entries)
					if err != nil {
						return "", err
					}
					display.rows = nil
					focus, notice, e := lfCommand(options, current, line)
					validationErr, display.notice = e, notice
					if e == nil && focus != "" {
						clear(cache)
						reveal = focus
						refresh()
					}
				case 's':
					if options.browse == nil {
						continue
					}
					byTime = !byTime
					options.browse.sortTime = byTime
					if index < len(panes[1].entries) {
						reveal = options.Join(current, panes[1].entries[index].Name)
					}
					if byTime && options.LocalFiles && !readLocalTimes {
						options.browse.event, options.browse.dir, options.browse.focus = 's', current, reveal
						return "", nil
					}
					refresh()
				case '$':
					key = 'w'
					fallthrough
				case ' ', 'p', 'm', 'w', '\t':
					if options.browse == nil {
						continue
					}
					var entry dirlist.Entry
					if index < len(panes[1].entries) {
						entry = panes[1].entries[index]
					}
					done, e := options.browse.key(key, options, current, entry)
					validationErr = e
					if key == ' ' && e == nil && entry.Name != "" {
						move(index + 1)
					}
					if done {
						return "", nil
					}
				case '/', '?':
					query = query[:0]
					inputMode = key
					validationErr = nil
				case 'n', 'N':
					if searchPattern != "" {
						direction := searchDirection
						if key == 'N' {
							direction = -direction
						}
						search(direction)
					}
				case 'g':
					if goToTop {
						move(0)
					}
				case 'G':
					move(len(panes[1].entries) - 1)
				case 3, 'q':
					return "", context.Canceled
				case 'k', keyUp:
					move(index - 1)
				case 'j', keyDown:
					move(index + 1)
				case 'h', keyLeft:
					if options.archive != nil && current == "." {
						options.browse.event = 'h'
						return "", nil
					}
					if parent := options.Parent(current); parent != current {
						reveal = current
						current, index = parent, 0
						refresh()
					}
				case 'e', 'i':
					if options.archive != nil {
						continue
					}
					if index >= len(panes[1].entries) || panes[1].entries[index].IsDir {
						continue
					}
					variable := "EDITOR"
					if key == 'i' {
						variable = "PAGER"
					}
					command, err := lfFileCommand(ctx, variable, options.Join(current, panes[1].entries[index].Name), options.LocalFiles && startTerminal != nil)
					validationErr = err
					if errors.Is(err, errLFNonText) && options.browse != nil {
						validationErr = fmt.Errorf("%w; use o to open with the system", err)
					}
					if err != nil {
						continue
					}
					if err := runFileAction(variable, command.Run); err != nil {
						return "", err
					}
					if key == 'e' {
						delete(cache, current)
						editErr := validationErr
						refresh()
						validationErr = editErr
					}
				case 'o', 'l', keyRight, '\n':
					enter := key == '\n'
					if (options.browse != nil && enter) || (options.browse == nil && key == 'o') {
						continue
					}
					if index >= len(panes[1].entries) {
						continue
					}
					entry := panes[1].entries[index]
					name := current
					if entry.Name != "." {
						name = options.Join(current, entry.Name)
					}
					if options.browse != nil && !entry.IsDir {
						if options.OpenArchive != nil && archivefs.Supported(name) && (key == 'l' || key == keyRight) {
							options.browse.event = 'a'
							options.browse.focus = name
							options.browse.dir = current
							return "", nil
						}
						if options.archive != nil && (key == 'l' || key == 'o') && startTerminal != nil {
							err := runFileAction("Open", func() error { return options.archive.preview(ctx, name) })
							if err != nil {
								return "", err
							}
							continue
						}
					}
					if options.browse != nil && (key == 'o' || key == 'l' && !entry.IsDir) {
						if !options.LocalFiles || startTerminal == nil {
							validationErr = errors.New("System open is available for local paths")
							continue
						}
						if err := runFileAction("Open", func() error { return openLFPath(ctx, name) }); err != nil {
							return "", err
						}
						continue
					}
					if entry.IsDir {
						if !options.Directory || !enter {
							if name != current {
								reveal = ""
								current, index = name, 0
								refresh()
							}
							continue
						}
					} else if options.browse != nil || options.Directory {
						continue
					}
					return name, nil
				}
			}
		}
	}
}

func lfFileCommand(ctx context.Context, variable, name string, local bool) (*exec.Cmd, error) {
	if !local {
		return nil, fmt.Errorf("%s requires a local picker with terminal access", variable)
	}
	name, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	if err := checkLFText(name); err != nil {
		return nil, err
	}
	value := strings.TrimSpace(os.Getenv(variable))
	if value == "" {
		return nil, fmt.Errorf("%s is not set", variable)
	}
	argv, err := shell.ParseCommand(value)
	if err != nil || len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("invalid %s command", variable)
	}
	cmd := exec.CommandContext(ctx, argv[0], append(argv[1:], name)...)
	if cmd.Err != nil {
		return nil, fmt.Errorf("%s: %w", variable, cmd.Err)
	}
	cmd.Dir = filepath.Dir(name)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd, nil
}

func sortLFEntries(entries []dirlist.Entry, byTime bool) {
	slices.SortFunc(entries, func(a, b dirlist.Entry) int {
		if a.IsDir != b.IsDir {
			if a.IsDir {
				return -1
			}
			return 1
		}
		if byTime {
			if order := b.ModTime.Compare(a.ModTime); order != 0 {
				return order
			}
		}
		return cmp.Compare(a.Name, b.Name)
	})
}

func lfSearch(entries []dirlist.Entry, index int, pattern string, direction int) (int, bool) {
	fold := strings.IndexFunc(pattern, unicode.IsUpper) < 0
	if fold {
		pattern = strings.ToLower(pattern)
	}
	for range entries {
		index = (index + direction + len(entries)) % len(entries)
		name := entries[index].Name
		if fold {
			name = strings.ToLower(name)
		}
		if strings.Contains(name, pattern) {
			return index, true
		}
	}
	return index, false
}

type lfScreen struct {
	listScreen
	directory    string
	firstVisible int
	notice       string
}

func (s *lfScreen) draw(out io.Writer, options LFOptions, dir string, panes [3]lfPane, parentIndex, selected, width, height int, validationErr error, color bool, prompt string) error {
	width, height = max(1, width), max(1, height)
	lines := make([]string, 0, height)
	header := Render(color, Heading, CleanText(options.Title))
	if options.Host != "" {
		if header != "" {
			header += Render(color, Muted, "  ·  ")
		}
		if session := options.browse; session != nil && session.paired {
			for side, name := range session.hosts {
				if side > 0 {
					header += " "
				}
				label := " " + CleanText(name) + " "
				if side == session.side {
					header += "\x1b[7m" + label + "\x1b[27m"
				} else {
					header += Render(color, Muted, label)
				}
			}
		} else {
			header += Render(color, Accent, CleanText(options.Host))
		}
	}
	if height > 1 {
		lines = append(lines, ansi.Truncate(header, width-1, "…"))
	}
	listingDir := dir
	dir = options.displayPath(dir)
	if height > 2 {
		lines = append(lines, ansi.Truncate(CleanText(dir), width-1, "…"))
	}
	if height >= 5 {
		status := ""
		if options.browse != nil {
			status = options.browse.summary()
		}
		lines = append(lines, ansi.Truncate(status, width-1, "…"))
	}
	hint := "Enter Choose file  hjkl Move  q Quit"
	actions := ""
	if options.Directory {
		hint = "Enter Choose highlighted dir  hjkl Move  q Cancel"
		if selected < len(panes[1].entries) && panes[1].entries[selected].Name == "." {
			hint = "Enter Choose current dir  hjkl Move  q Cancel"
		}
	}
	if b := options.browse; b != nil && len(b.items) > 0 {
		hint = "p Paste here"
		if options.archive != nil {
			hint = "h Back to paste outside archive"
		}
		actions = "Esc Clear marks  Space Toggle mark"
		if b.oneMountDir() && b.items[0].Side == b.side {
			hint += "  Tab Switch sides, then m to mount"
		} else if b.paired {
			actions += "  Tab Switch"
			if b.oneMountDir() && options.archive == nil {
				hint += "  m Mount here"
			}
		}
	} else if b != nil {
		hint = "hjkl Move  : Command  r Refresh"
		if options.browse.sortTime {
			hint += "  s Sort(time)"
		} else {
			hint += "  s Sort(name)"
		}
		if options.browse.paired {
			hint += "  Tab Switch"
		}
		hint += "  / Search  q Quit"
		actions = "Space Mark  y Copy dir"
		if options.archive != nil {
			actions += "  o Open"
		} else {
			if options.LocalFiles {
				actions += "  o Open  e Editor  i Pager"
			}
			actions += "  w/$ Shell"
		}
	}
	showActions := actions != "" && height >= 6
	// Keep the current directory visible even on very narrow terminals.
	widths := [3]int{width / 4, width / 3, width - width/4 - width/3 - 3}
	if width < 15 {
		widths = [3]int{0, width - 1, 0}
	}
	rows := height - len(lines) - 1
	if showActions {
		rows--
	}
	if s.directory != dir {
		s.directory, s.firstVisible = dir, 0
	}
	if rows > 0 {
		lastStart := max(0, len(panes[1].entries)-rows)
		s.firstVisible = max(selected-rows+1, min(s.firstVisible, selected, lastStart))
	}
	start := [3]int{max(0, parentIndex-rows+1), s.firstVisible, 0}
	var b strings.Builder
	for row := 0; row < rows; row++ {
		for p, w := range widths {
			if w <= 0 {
				continue
			}
			if p > 0 && widths[p-1] > 0 {
				b.WriteString(Render(color, Muted, "│"))
			}
			i := row + start[p]
			text := ""
			style := Color("")
			margin := " "
			if i < len(panes[p].entries) {
				entry := panes[p].entries[i]
				text = CleanText(entry.Name)
				if p == 1 && options.browse != nil && options.browse.marked(options, listingDir, entry) {
					margin = Render(color, Accent, "▌")
				}
				if entry.IsDir {
					text += "/"
					style = Muted
					if p == 1 {
						style = Info
					}
				}
			} else if i == 0 && panes[p].loading {
				text = "…"
				style = Muted
			} else if i == 0 && panes[p].err != nil {
				text = CleanText(panes[p].err.Error())
				style = Warning
			}
			textWidth := w
			if w >= 8 && width >= 15 || options.browse != nil && p == 1 {
				b.WriteString(margin)
				textWidth--
			}
			text = ansi.Truncate(text, textWidth, "…")
			padding := strings.Repeat(" ", max(0, textWidth-ansi.StringWidth(text)))
			if p == 1 && i == selected && i < len(panes[1].entries) {
				b.WriteString("\x1b[7m" + text + padding + "\x1b[27m")
				continue
			}
			if p == 0 && i == parentIndex {
				style = Heading
			}
			b.WriteString(Render(color, style, text))
			b.WriteString(padding)
		}
		lines = append(lines, b.String())
		b.Reset()
	}
	if showActions {
		lines = append(lines, lfShortcutLine(color, actions, width-1))
	}
	var footer string
	var cursorColumn int
	if prompt != "" {
		footer = ansi.Truncate(CleanText(prompt), width-1, "…")
		cursorColumn = ansi.StringWidth(footer) + 1
	} else if validationErr != nil {
		footer = Render(color, Warning, ansi.Truncate(CleanText(validationErr.Error()), width-1, "…"))
	} else if s.notice != "" {
		notice := CleanText(s.notice)
		if strings.HasSuffix(notice, " (copied)") && ansi.StringWidth(notice) >= width {
			notice = ansi.TruncateLeft(notice, ansi.StringWidth(notice)-width+2, "…")
		}
		footer = Render(color, Muted, ansi.Truncate(notice, width-1, ""))
	} else {
		footer = lfShortcutLine(color, hint, width-1)
	}
	return s.paint(out, width, append(lines, footer), cursorColumn)
}

// Keep a shortcut and its label together on narrow terminals.
func lfShortcutLine(color bool, line string, width int) string {
	for len(line) > width {
		end := strings.LastIndex(line, "  ")
		if end < 0 {
			return ""
		}
		line = line[:end]
	}
	return shortcutLine(color, line)
}
