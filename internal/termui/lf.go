package termui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/zipfs"
)

func LocalFileSelection(dir string) LFOptions {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return LFOptions{
		Dir: dir, Title: "Files", Host: localFileHost(), LocalFiles: true,
		Join: func(dir, name string) string { return filepath.Join(dir, name) }, Parent: filepath.Dir,
		ReadDir: func(_ context.Context, name string) ([]files.DirEntry, error) {
			return files.FromDirEntries(os.ReadDir(name))
		},
		ReadAhead: func(_ context.Context, name string, limit int) ([]files.DirEntry, error) {
			dir, err := os.Open(name)
			if err != nil {
				return nil, err
			}
			defer dir.Close()
			return files.ReadDirWithinLimit(dir.ReadDir, limit)
		},
	}
}

func localFileHost() string {
	if host, _ := os.Hostname(); host != "" {
		return host
	}
	return "localhost"
}

// LFOptions supplies path operations and directory listings for a picker.
type LFOptions struct {
	OpenArchive files.OpenReadFile
	archive     *lfArchive
	reveal      string
	notice      string

	Dir        string
	ReadDir    func(context.Context, string) ([]files.DirEntry, error)
	ReadAhead  func(context.Context, string, int) ([]files.DirEntry, error) // Complete listings up to the entry limit.
	Join       func(string, string) string
	Parent     func(string) string
	Title      string
	Host       string
	LocalFiles bool        // The listed paths belong to this process's filesystem.
	Position   *LFPosition // Enables Tab handoff and remembers the current view.
	browse     *browseSession
}

// runLF browses one view until the user quits or requests a change of view.
func runLF(ctx context.Context, options LFOptions, terminal pickerTerminal) (string, error) {
	if options.Dir == "" {
		return "", errors.New("directory is unavailable")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	current, index := options.Dir, 0
	reveal := options.reveal
	var validationErr error
	byTime := options.browse.sortTime
	if options.LocalFiles && options.archive == nil && byTime {
		options.ReadDir = func(_ context.Context, dir string) ([]files.DirEntry, error) {
			return files.DirEntriesWithModTimes(os.ReadDir(dir))
		}
	}
	listings := newLFListings(ctx, options, byTime)
	updateCursor := func() {
		if listings.panes[1].err == nil {
			listings.panes[1].entries = append([]files.DirEntry{{Name: ".", IsDir: true}}, listings.panes[1].entries...)
		}
		index = min(index, max(0, len(listings.panes[1].entries)-1))
		if reveal != "" {
			for i, entry := range listings.panes[1].entries {
				if options.Join(current, entry.Name) == reveal {
					index = i
					break
				}
			}
			reveal = ""
		}
		listings.preview(index)
	}
	refresh := func() {
		validationErr = nil
		listings.open(current)
		if !listings.panes[1].loading {
			updateCursor()
		}
	}
	refresh()
	color := ColorEnabled(os.Stdout)
	var decoder keyDecoder
	var awaitingG bool
	var searchPattern, searchWhenLoaded string
	searchDirection := 1
	search := func(direction int) {
		next, ok := lfSearch(listings.panes[1], index, searchPattern, direction)
		if !ok {
			validationErr = fmt.Errorf("No match for %q", searchPattern)
			return
		}
		validationErr = nil
		index = next
		listings.preview(index)
	}
	move := func(next int) {
		next = max(0, min(next, len(listings.panes[1].entries)-1))
		if next != index {
			index = next
			listings.preview(index)
		}
	}
	display := lfScreen{notice: options.notice}
	escape := func() {
		awaitingG = false
		validationErr, display.notice = nil, ""
	}
	size, resized := watchScreenSize(ctx)
	for {
		if err := display.draw(terminal.out, options, current, listings.panes, listings.parentIndex, index, size.width, size.height, validationErr, color); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-decoder.escape:
			decoder.finishEscape()
			escape()
		case size = <-resized:
		case <-listings.hover:
			listings.hover = nil
			listings.continuePreview()
		case result := <-listings.results:
			if listings.accept(result) {
				updateCursor()
				if searchWhenLoaded == current {
					searchWhenLoaded = ""
					if result.err == nil {
						search(searchDirection)
					}
				}
			}
			listings.continuePreview()
		case event, ok := <-terminal.input:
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
					continue
				}
				if key == 0x1b {
					escape()
					continue
				}
				goToTop := key == 'g' && awaitingG
				awaitingG = key == 'g' && !goToTop
				display.notice = ""
				var entry files.DirEntry
				if index < len(listings.panes[1].entries) {
					entry = listings.panes[1].entries[index]
				}
				switch key {
				case 'e', 'i', 'o':
					if !options.LocalFiles || entry.Name == "" || entry.IsDir && (key != 'o' || options.archive != nil) {
						continue
					}
					if options.archive != nil && key == 'e' {
						validationErr = errors.New("Archive members are read-only")
						continue
					}
					options.browse.event, options.browse.focus = key, options.Join(current, entry.Name)
					return current, nil
				case '/', '?':
					line, err := readPickerLine(ctx, terminal.out, terminal.input, &decoder, key)
					display.rows = nil
					if errors.Is(err, readline.ErrInterrupt) {
						continue
					}
					if err != nil {
						return "", err
					}
					validationErr = nil
					if line != "" {
						searchPattern, searchDirection = line, 1
						if key == '?' {
							searchDirection = -1
						}
						if listings.panes[1].loading {
							searchWhenLoaded = current
						} else {
							searchWhenLoaded = ""
							search(searchDirection)
						}
					}
				case 'r', 's', '\t':
					b := options.browse
					if key == '\t' && b.hosts[1] == "" && !b.paired {
						continue
					}
					b.event = key
					if key == 's' {
						b.sortTime = !b.sortTime
					}
					b.focus = reveal
					if entry.Name != "" {
						b.focus = options.Join(current, entry.Name)
					}
					return current, nil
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
					move(len(listings.panes[1].entries) - 1)
				case 'q':
					options.browse.event = key
					return current, nil
				case 3:
					return "", context.Canceled
				case 'k', keyUp:
					move(index - 1)
				case 'j', keyDown:
					move(index + 1)
				case 'h', keyLeft:
					if options.archive != nil && current == "." {
						options.browse.event = 'h'
						return current, nil
					}
					if parent := options.Parent(current); parent != "" && parent != current {
						reveal = current
						current, index = parent, 0
						refresh()
					}
				case 'l', keyRight:
					if entry.Name == "" {
						continue
					}
					name := listings.panes[1].row(entry).path
					if !entry.IsDir && options.OpenArchive != nil && zipfs.Supported(name) {
						options.browse.event, options.browse.focus = 'a', name
						return current, nil
					}
					if entry.IsDir && name != current {
						reveal = ""
						current, index = name, 0
						refresh()
					}
				}
			}
		}
	}
}

func sortLFEntries(entries []files.DirEntry, byTime bool) {
	slices.SortFunc(entries, func(a, b files.DirEntry) int {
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

func lfSearch(pane lfPane, index int, pattern string, direction int) (int, bool) {
	fold := strings.IndexFunc(pattern, unicode.IsUpper) < 0
	if fold {
		pattern = strings.ToLower(pattern)
	}
	for range pane.entries {
		index = (index + direction + len(pane.entries)) % len(pane.entries)
		name := pane.row(pane.entries[index]).label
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

func (s *lfScreen) draw(out io.Writer, options LFOptions, dir string, panes [3]lfPane, parentIndex, selected, width, height int, validationErr error, color bool) error {
	width, height = max(1, width), max(1, height)
	lines := make([]string, 0, height)
	header := Render(color, Heading, CleanText(options.Title))
	if options.Host != "" {
		if header != "" {
			header += Render(color, Muted, "  ·  ")
		}
		if session := options.browse; session.hosts[1] != "" {
			header += machineTabs(color, session.hosts, session.side)
		} else {
			header += Render(color, Accent, CleanText(options.Host))
		}
	}
	if height > 1 {
		lines = append(lines, ansi.Truncate(header, width-1, "…"))
	}
	if options.archive != nil {
		dir = archiveMemberPath(options.archive.name, dir)
	}
	if height > 2 {
		lines = append(lines, ansi.Truncate(CleanText(dir), width-1, "…"))
	}
	hint := "q Return path"
	if options.browse.hosts[1] != "" || options.browse.paired {
		hint += "  Tab Switch"
	}
	if options.LocalFiles {
		hint += "  o Open  i Pager"
	}
	if options.LocalFiles && options.archive == nil {
		hint += "  e Edit"
	}
	hint += "  hjkl Navigate  / Search  r Refresh"
	if options.browse.sortTime {
		hint += "  s Sort(time)"
	} else {
		hint += "  s Sort(name)"
	}
	// Keep the current directory visible even on very narrow terminals.
	widths := [3]int{width / 4, width / 3, width - width/4 - width/3 - 3}
	if width < 15 {
		widths = [3]int{0, width - 1, 0}
	}
	rows := height - len(lines) - 1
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
			if i < len(panes[p].entries) {
				entry := panes[p].entries[i]
				item := panes[p].row(entry)
				text = CleanText(item.label)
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
			if w >= 8 && width >= 15 {
				b.WriteByte(' ')
				textWidth--
			}
			text = ansi.Truncate(text, textWidth, "…")
			padding := strings.Repeat(" ", max(0, textWidth-ansi.StringWidth(text)))
			if p == 1 && i == selected && i < len(panes[1].entries) {
				b.WriteString(highlight.Styled(text + padding))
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
	var footer string
	if validationErr != nil {
		footer = Render(color, Warning, ansi.Truncate(CleanText(validationErr.Error()), width-1, "…"))
	} else if s.notice != "" {
		footer = Render(color, Muted, ansi.Truncate(CleanText(s.notice), width-1, ""))
	} else {
		footer = lfShortcutLine(color, hint, width-1)
	}
	return s.paint(out, width, append(lines, footer))
}

// Keep a shortcut and its label together on narrow terminals.
func lfShortcutLine(color bool, line string, width int) string {
	for ansi.StringWidth(line) > width {
		end := strings.LastIndex(line, "  ")
		if end < 0 {
			return ""
		}
		line = line[:end]
	}
	return shortcutLine(color, line)
}

type browseSession struct {
	hosts    [2]string
	side     int
	focus    string
	sortTime bool
	paired   bool
	event    rune
}

type browseTab struct {
	files   LFOptions
	archive *LFOptions
}

type BrowsedDirectory struct {
	Path       string
	Local      bool
	SwitchHost bool
}

// LFPosition remembers a view between foreground visits without keeping files open.
type LFPosition struct {
	dir, focus                        string
	archive, archiveDir, archiveFocus string
	sortTime                          bool
}

func (t *browseTab) close() {
	if t.archive != nil {
		t.archive.archive.close()
		t.archive = nil
	}
}

// Each side keeps its directory and cursor.
func (c *LocalConsole) Browse(ctx context.Context, local LFOptions, remote *LFOptions) (BrowsedDirectory, error) {
	tabs := [2]browseTab{{files: local}}
	defer tabs[0].close()
	defer tabs[1].close()
	state := browseSession{paired: local.Position != nil}
	if p := local.Position; p != nil && p.dir != "" {
		tab := &tabs[0]
		tab.files.Dir, tab.files.reveal, state.sortTime = p.dir, p.focus, p.sortTime
		if p.archive != "" {
			archive, err := openLFArchive(ctx, tab.files, p.archive)
			if err != nil {
				tab.files.notice = err.Error()
			} else {
				archive.Dir, archive.reveal = p.archiveDir, p.archiveFocus
				tab.archive = archive
			}
		}
	}
	if remote != nil {
		tabs[1].files = *remote
		state.hosts = [2]string{local.Host + " (here)", remote.Host}
		state.side = 1
	}
	for {
		tab := &tabs[state.side]
		view := &tab.files
		if tab.archive != nil {
			view = tab.archive
		}
		view.browse = &state
		terminal, err := openPickerTerminal(ctx)
		if err != nil {
			return BrowsedDirectory{}, err
		}
		dir, err := runLF(ctx, *view, terminal)
		if err := errors.Join(err, terminal.close()); err != nil {
			return BrowsedDirectory{}, err
		}
		view.Dir, view.reveal, view.notice = dir, state.focus, ""
		switch state.event {
		case 'q':
			return BrowsedDirectory{Path: tab.files.Dir, Local: tab.files.LocalFiles}, nil
		case '\t':
			if p := local.Position; p != nil {
				*p = LFPosition{dir: tab.files.Dir, focus: tab.files.reveal, sortTime: state.sortTime}
				if tab.archive != nil {
					p.archive, p.archiveDir, p.archiveFocus = view.archive.name, dir, state.focus
				}
				return BrowsedDirectory{SwitchHost: true}, nil
			}
			state.side = 1 - state.side
		case 'a', 'r':
			name := state.focus
			if state.event == 'r' {
				if view.archive == nil {
					continue
				}
				name = view.archive.name
			}
			archive, err := openLFArchive(ctx, tab.files, name)
			if err != nil {
				view.notice = err.Error()
				continue
			}
			if state.event == 'r' {
				archive.Dir, archive.reveal = dir, state.focus
			}
			tab.close()
			tab.archive = archive
			continue
		case 'e', 'i', 'o':
			if err := c.Close(); err != nil {
				return BrowsedDirectory{}, err
			}
			var err error
			if view.archive != nil {
				err = view.archive.preview(ctx, state.focus, state.event)
			} else {
				err = openLFFile(ctx, state.event, state.focus)
			}
			if openErr := c.open(); openErr != nil {
				return BrowsedDirectory{}, errors.Join(err, openErr)
			}
			if err != nil {
				view.notice = err.Error()
			}
			continue
		case 'h':
			tab.close()
			continue
		case 's':
			continue
		}
	}
}
