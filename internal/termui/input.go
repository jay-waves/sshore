package termui

import (
	"errors"
	"fmt"
	"github.com/chzyer/readline"
	"golang.org/x/term"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"
)

// Input owns one history-free line editor until Close returns stdin to its caller.
type Input struct {
	completionMu  sync.Mutex
	editor        *readline.Instance
	choices       []string
	color         bool
	restoreOutput func() error
}

// NewInputFrom creates an editor whose input is supplied by the caller.
func NewInputFrom(stdin io.ReadCloser) (*Input, error) {
	p := &Input{}
	config := &readline.Config{
		Stdin: stdin, AutoComplete: p, HistoryLimit: -1, DisableAutoSaveHistory: true,
		InterruptPrompt: "^C", EOFPrompt: "",
	}
	restore, ansi := configureInputTerminal(config)
	p.restoreOutput = restore
	p.color = ansi && ColorEnabled(os.Stdout)
	editor, err := readline.NewEx(config)
	if err != nil {
		_ = restore()
		return nil, err
	}
	p.editor = editor
	return p, nil
}

func (p *Input) Read(prompt string) (string, error) {
	line, err := p.ReadChoice(prompt, nil)
	return strings.TrimSpace(line), err
}

func (p *Input) ReadChoice(prompt string, choices []string) (string, error) {
	p.completionMu.Lock()
	p.choices = choices
	p.completionMu.Unlock()
	p.editor.SetPrompt(FormatPrompt(p.color, prompt))
	// ReadlineWithDefault draws the prompt before entering raw mode. Enter
	// first so an immediate Ctrl-C reaches the editor as an input byte.
	if err := p.editor.Config.FuncMakeRaw(); err != nil {
		return "", fmt.Errorf("prepare confirmation input: %w", err)
	}
	return p.editor.ReadlineWithDefault("")
}

// ConfirmYes accepts an explicit affirmative answer to a default-no prompt.
func ConfirmYes(line string) bool {
	answer := strings.TrimSpace(line)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

func (p *Input) Close() error {
	if p.editor == nil {
		return nil
	}
	err := p.editor.Close()
	p.editor = nil
	if p.restoreOutput != nil {
		err = errors.Join(err, p.restoreOutput())
		p.restoreOutput = nil
	}
	return err
}

func (p *Input) Do(line []rune, pos int) ([][]rune, int) {
	p.completionMu.Lock()
	defer p.completionMu.Unlock()
	if len(p.choices) > 0 && pos == len(line) {
		prefix := string(line)
		var candidates [][]rune
		for _, choice := range p.choices {
			if strings.HasPrefix(choice, prefix) {
				candidates = append(candidates, []rune(choice[len(prefix):]))
			}
		}
		return candidates, pos
	}
	return nil, 0
}

// Use ANSI palette indices rather than RGB values so Base16 and other terminal
// themes supply status colors. Only local UI uses this formatter;
// PTY bytes and protocol streams must never be decorated. Reset foreground color
// immediately, including after prompts, so typed paths do not inherit it.
// Respect NO_COLOR, redirected output and TERM=dumb. Progress/status use stderr;
// listings remain plain stdout. Sanitize control characters in displayed paths
// and errors while preserving readable UTF-8; never filter the remote PTY stream.

type Color string

const (
	Info    Color = "36"
	Success Color = "32"
	Warning Color = "33"
	Error   Color = "31"
)

func ColorEnabled(f *os.File) bool {
	return os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd())) && supportsANSI(f)
}

func CleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '\ufffd'
		}
		return r
	}, s)
}
