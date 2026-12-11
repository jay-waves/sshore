package shell

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FormatCommand shows an argument vector as command text, preserving argument boundaries.
func FormatCommand(argv []string) string {
	words := make([]string, len(argv))
	for i, arg := range argv {
		words[i] = arg
		if arg == "" || strings.ContainsAny(arg, "\"'`") || strings.ContainsFunc(arg, func(r rune) bool {
			return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == utf8.RuneError
		}) {
			words[i] = strconv.Quote(arg)
		}
	}
	return strings.Join(words, " ")
}

// QuotePOSIX quotes one argument for a POSIX shell.
func QuotePOSIX(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
