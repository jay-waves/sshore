package files

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const MaxContentMatches = 50

type ContentMatch struct {
	Path    string // Slash-separated path relative to the searched directory.
	Line    int
	Excerpt string
}

type ContentResults struct {
	Matches []ContentMatch
	Limited bool
	Unread  bool
}

func ValidateContentQuery(query string) error {
	if len(query) == 0 || len(query) > 1024 || !utf8.ValidString(query) || strings.ContainsFunc(query, unicode.IsControl) {
		return errors.New("enter a single line of text up to 1024 bytes")
	}
	return nil
}
