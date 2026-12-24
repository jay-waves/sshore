package termui

import "testing"

type commandCompleter struct{}

func (commandCompleter) Do([]rune, int) ([][]rune, int) {
	return [][]rune{[]rune("at"), []rune("d")}, 1
}

func TestConsoleCompletionPreservesSuffix(t *testing.T) {
	var c consoleCompletion
	c.set(commandCompleter{})
	line, pos := []rune("c file"), 1
	for _, want := range []string{"cat", "cd", "cat"} {
		c.Do(line, pos)
		var changed bool
		line, pos, changed = c.changed(line, pos, '\t')
		if !changed || string(line) != want+" file" || pos != len(want) {
			t.Fatalf("got %q at %d, want %q at %d", line, pos, want+" file", len(want))
		}
	}
}
