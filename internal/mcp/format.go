package mcp

// Text for agents: compact result tables, value and size caps, and error
// messages with the engine's code and a position hint.

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// valueCap is the longest value shown, in characters.
const valueCap = 1_000

// textCap is the rough size of one text result, in bytes.
const textCap = 60_000

// cutValue cuts a value to valueCap characters, saying how long it was.
func cutValue(v string) string {
	total := utf8.RuneCountInString(v)
	if total <= valueCap {
		return v
	}
	return fmt.Sprintf("%s… (%d chars)", firstChars(v, valueCap), total)
}

// firstChars returns the first n characters of s.
func firstChars(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

var cellEscaper = strings.NewReplacer(
	`\`, `\\`,
	"|", `\|`,
	"\r", `\r`,
	"\n", `\n`,
	"\t", `\t`,
)

// cell is a value as one table cell: on one line and without bare `|`.
func cell(v *string) string {
	if v == nil {
		return "NULL"
	}
	return cellEscaper.Replace(cutValue(*v))
}

func tableLine(cells []string) string {
	var b strings.Builder
	b.WriteString("|")
	for _, c := range cells {
		b.WriteString(" ")
		b.WriteString(c)
		b.WriteString(" |")
	}
	b.WriteString("\n")
	return b.String()
}

// table is a Markdown table of rows within budget bytes. Returns the text
// and the rows it holds (values already cut).
func table(columns []model.ColumnInfo, rows []model.Row, budget int) (string, [][]*string) {
	head := make([]string, len(columns))
	sep := make([]string, len(columns))
	for i, c := range columns {
		name := c.Name
		head[i] = cell(&name)
		sep[i] = "---"
	}
	var text strings.Builder
	text.WriteString(tableLine(head))
	text.WriteString(tableLine(sep))
	kept := [][]*string{}
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = cell(v)
		}
		r := tableLine(cells)
		if text.Len()+len(r) > budget && len(kept) > 0 {
			break
		}
		text.WriteString(r)
		values := make([]*string, len(row))
		for i, v := range row {
			if v != nil {
				c := cutValue(*v)
				values[i] = &c
			}
		}
		kept = append(kept, values)
	}
	return text.String(), kept
}

// plural is "1 row" / "3 rows".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	for _, e := range []string{"s", "x", "ch", "sh"} {
		if strings.HasSuffix(word, e) {
			return fmt.Sprintf("%d %ses", n, word)
		}
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// lineCol is the line and column (1-based) of a character offset.
func lineCol(sql string, pos int) (int, int) {
	line, col := 1, 1
	i := 0
	for _, c := range sql {
		if i == pos {
			break
		}
		i++
		if c == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// errorText is the error as an agent should read it: engine code and
// message, then detail, hint and where in the SQL it happened. sql is nil
// when the error is not about a statement.
func errorText(err error, sql *string) string {
	e := apperr.From(err)
	var out string
	switch {
	case e.Code != "":
		out = fmt.Sprintf("Error %s: %s", e.Code, e.Message)
	case e.Kind == apperr.Database:
		out = "Database error: " + e.Message
	case e.Kind == apperr.Connection:
		out = "Connection error: " + e.Message
	case e.Kind == apperr.Cancelled:
		out = "Cancelled: " + e.Message
	default:
		out = e.Message
	}
	if e.Detail != "" {
		out += "\nDetail: " + e.Detail
	}
	if e.Hint != "" {
		out += "\nHint: " + e.Hint
	}
	if e.Position != nil && *e.Position >= 0 && sql != nil {
		pos := *e.Position
		line, col := lineCol(*sql, pos)
		near := []rune{}
		i := 0
		for _, c := range *sql {
			if i >= pos+40 {
				break
			}
			if i >= pos {
				if c == '\n' {
					c = ' '
				}
				near = append(near, c)
			}
			i++
		}
		out += fmt.Sprintf("\nAt line %d, column %d", line, col)
		if n := string(near); strings.TrimSpace(n) != "" {
			out += ", near: " + strings.TrimRightFunc(n, isUnicodeSpace)
		}
	}
	return out
}
