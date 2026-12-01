package termui

import (
	"fmt"
	"io"
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/charmbracelet/x/ansi"
)

type TableCell struct {
	Text  string
	Color Color
}

// WriteTable reserves the fixed columns before truncating the detail column.
func WriteTable(out io.Writer, rows [][]TableCell, screenWidth, currentRow int, color bool) {
	if len(rows) == 0 || len(rows[0]) == 0 {
		return
	}
	columns := len(rows[0])
	last := columns - 1
	widths := make([]int, columns)
	data := make([][]string, len(rows))
	for i, row := range rows {
		data[i] = make([]string, columns)
		for j, cell := range row[:min(len(row), columns)] {
			text := CleanText(cell.Text)
			if j < last {
				widths[j] = max(widths[j], ansi.StringWidth(text))
			}
			data[i][j] = text
		}
	}
	limit := screenWidth
	for _, width := range widths[:last] {
		limit -= width + 2
	}
	borderLimit := limit - columns - 3
	bordered := screenWidth >= 64 && borderLimit > 0 && ansi.StringWidth(data[0][last]) <= borderLimit
	header, current := Heading, Accent
	if bordered {
		header, current = Accent, Info
		limit = borderLimit
	}
	for i, row := range data {
		if screenWidth > 0 && limit <= 0 {
			row = row[:last]
			data[i] = row
		} else if screenWidth > 0 {
			row[last] = ansi.Truncate(row[last], limit, "…")
		}
		var rowStyle Color
		switch i {
		case 0:
			rowStyle = header
		case currentRow:
			rowStyle = current
		}
		for j, text := range row {
			style := rowStyle
			if style == "" && j < len(rows[i]) {
				style = rows[i][j].Color
			}
			row[j] = Render(color && style != "", style, text)
			if !bordered && j+1 < len(row) {
				row[j] += strings.Repeat(" ", widths[j]-ansi.StringWidth(text)+2)
			}
		}
		if !bordered {
			fmt.Fprintln(out, strings.Join(row, ""))
		}
	}
	if !bordered {
		return
	}
	padding := lipgloss.NewStyle().Padding(0, 1)
	t := table.New().Headers(data[0]...).Rows(data[1:]...).Border(lipgloss.RoundedBorder()).
		StyleFunc(func(int, int) lipgloss.Style { return padding })
	if color {
		t.BorderStyle(lipgloss.NewStyle().Foreground(ansi.BrightBlack))
	}
	fmt.Fprintln(out, t.String())
}
