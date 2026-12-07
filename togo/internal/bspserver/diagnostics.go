package bspserver

import (
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nikeee/cappu/internal/compiler"
	"github.com/nikeee/cappu/internal/lsp"
)

// diagnosticRange is the range a diagnostic at a 1-based line and column of
// text underlines: the token at the column (tokenEnd), or the line without its
// indentation and trailing blanks when there is no column or no token there
// (javac points just past the last token for a missing `;`). The column, like
// the range, counts UTF-16 code units: javac counts Java chars, and BSP
// positions are LSP's. A line the text does not have keeps the zero-width
// position.
func diagnosticRange(text string, line, column int) lsp.Range {
	l := max(line-1, 0)
	lineStarts := compiler.ComputeLineStarts(text)
	if l >= len(lineStarts) {
		pos := lsp.Position{Line: l, Character: max(column-1, 0)}
		return lsp.Range{Start: pos, End: pos}
	}
	content := text[lineStarts[l]:]
	if l+1 < len(lineStarts) {
		content = content[:lineStarts[l+1]-lineStarts[l]]
	}
	content = strings.TrimRight(content, "\r\n")
	start := len(content)
	units := 0
	for i, r := range content {
		if units >= column-1 {
			start = i
			break
		}
		units += utf16.RuneLen(r)
	}
	end := tokenEnd(content, start)
	if column < 1 || end == start {
		start = len(content) - len(strings.TrimLeft(content, " \t"))
		end = max(len(strings.TrimRight(content, " \t")), start)
	}
	return lsp.Range{
		Start: lsp.Position{Line: l, Character: utf16Len(content[:start])},
		End:   lsp.Position{Line: l, Character: utf16Len(content[:end])},
	}
}

// tokenEnd is the end of the token at byte offset i of a line: an identifier or
// number, a string or char literal (to its closing quote, else the line end),
// a `.` with the name after it (javac points at the dot of a member it cannot
// find), or one other character. i itself at a blank or the line end.
func tokenEnd(s string, i int) int {
	if i >= len(s) {
		return i
	}
	r, size := utf8.DecodeRuneInString(s[i:])
	switch {
	case identifierPart(r):
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if !identifierPart(r) {
				break
			}
			i += size
		}
		return i
	case r == '"' || r == '\'':
		for j := i + 1; j < len(s); j++ {
			switch s[j] {
			case '\\':
				j++
			case byte(r):
				return j + 1
			}
		}
		return len(s)
	case r == '.' && i+1 < len(s):
		if next, _ := utf8.DecodeRuneInString(s[i+1:]); identifierPart(next) {
			return tokenEnd(s, i+1)
		}
	case unicode.IsSpace(r):
		return i
	}
	return i + size
}

func identifierPart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}
