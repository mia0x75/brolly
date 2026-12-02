package parsers

import (
	"bufio"
	"context"
	"encoding"
	"fmt"
	"io"
	"strings"
	"unicode"
)

const utf8BOM = "\uFEFF"

// Lines splits `r` into a series of lines.
//
// Empty lines are skipped, and comments are stripped.
func Lines(r io.Reader) SeriesParser[string] {
	return newLines(r)
}

// LinesAs returns a parser that parses each line of `r` as a `T`.
func LinesAs[TPtr TextUnmarshaler[T], T any](r io.Reader) SeriesParser[*T] {
	return UnmarshalEach[TPtr](Lines(r))
}

// UnmarshalEach returns a parser that unmarshals each string of `inner` as a `T`.
func UnmarshalEach[TPtr TextUnmarshaler[T], T any](inner SeriesParser[string]) SeriesParser[*T] {
	stringToBytes := func(s string) []byte {
		return []byte(s)
	}

	return TryAdaptMethod(Adapt(inner, stringToBytes), TPtr.UnmarshalText)
}

type TextUnmarshaler[T any] interface {
	encoding.TextUnmarshaler
	*T
}

type lines struct {
	scanner *bufio.Scanner
	lineNo  uint
}

func newLines(r io.Reader) SeriesParser[string] {
	scanner := bufio.NewScanner(r)
	scanner.Split(bufio.ScanLines)

	return &lines{scanner: scanner}
}

func (l *lines) Position() string {
	return fmt.Sprintf("line %d", l.lineNo)
}

func (l *lines) Next(ctx context.Context) (string, error) {
	for {
		l.lineNo++

		if err := ctx.Err(); err != nil {
			return "", NewNonResumableError(err)
		}

		if !l.scanner.Scan() {
			break
		}

		text := l.scanner.Text()
		if l.lineNo == 1 {
			// Editors on Windows often save lists with a UTF-8 byte order mark.
			text = strings.TrimPrefix(text, utf8BOM)
		}

		text = strings.TrimSpace(text)

		if len(text) == 0 {
			continue // empty line
		}

		if strings.HasPrefix(text, "!") || (l.lineNo == 1 && strings.HasPrefix(text, "[Adblock")) {
			continue // Adblock comment or identifier header
		}

		text = stripLineComment(text)
		if text == "" {
			continue
		}

		return text, nil
	}

	err := l.scanner.Err()
	if err != nil {
		// bufio.Scanner does not support continuing after an error
		return "", NewNonResumableError(err)
	}

	return "", NewNonResumableError(io.EOF)
}

func stripLineComment(text string) string {
	start := 0
	entryEnd := strings.IndexFunc(text, unicode.IsSpace)
	if entryEnd < 0 {
		entryEnd = len(text)
	}
	entry := text[:entryEnd]
	if strings.HasPrefix(strings.TrimPrefix(entry, "||"), "/") {
		// Preserve a complete regex token, or the complete regex before an adjacent comment.
		for end := entryEnd; end > 0; end-- {
			if end != entryEnd && text[end] != '#' {
				continue
			}
			if isRegex(strings.TrimSuffix(strings.TrimPrefix(text[:end], "||"), "^")) {
				start = end

				break
			}
		}
	}
	if idx := strings.IndexByte(text[start:], '#'); idx >= 0 {
		return strings.TrimRightFunc(text[:start+idx], unicode.IsSpace)
	}

	return text
}
