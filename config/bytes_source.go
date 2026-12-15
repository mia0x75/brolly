//go:generate go tool go-enum -f=$GOFILE --marshal --names --values
package config

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mia0x75/brolly/util"
)

const maxTextSourceDisplayLen = 12

// var BytesSourceNone = BytesSource{}

// BytesSourceType supported BytesSource types. ENUM(
// text=1 // Inline YAML block.
// http   // HTTP(S).
// file   // Local file.
// )
type BytesSourceType uint16

type BytesSource struct {
	Type  BytesSourceType
	From  string
	Proxy string `yaml:"-"`
}

// UnmarshalYAML requires a scalar so YAML mappings cannot populate the struct fields.
func (s *BytesSource) UnmarshalYAML(unmarshal func(any) error) error {
	var source string
	if err := unmarshal(&source); err != nil {
		return fmt.Errorf("list source must be a string: %w", err)
	}

	return s.UnmarshalText([]byte(source))
}

func (s BytesSource) String() string {
	switch s.Type {
	case BytesSourceTypeText:
		break

	case BytesSourceTypeHttp:
		return util.RedactURL(s.From)

	case BytesSourceTypeFile:
		return "file://" + s.From

	default:
		return fmt.Sprintf("unknown source (%s: %s)", s.Type, s.From)
	}

	text := s.From
	truncated := false

	if idx := strings.IndexRune(text, '\n'); idx != -1 {
		truncated = idx < len(text)-1
		text = text[:idx]
	}

	if len(text) > maxTextSourceDisplayLen { // truncate
		text = text[:maxTextSourceDisplayLen]
		truncated = true
	}

	if truncated {
		return text + "..."
	}

	return text
}

// UnmarshalText implements `encoding.TextUnmarshaler`.
func (s *BytesSource) UnmarshalText(data []byte) error {
	*s = newBytesSource(string(data))
	if s.Type == BytesSourceTypeText || !strings.Contains(s.From, "-proxy=") {
		return nil
	}
	fields := strings.Fields(s.From)
	if len(fields) < 2 || !strings.HasPrefix(fields[1], "-proxy=") {
		return nil
	}
	if !strings.HasPrefix(s.From, "http://") && !strings.HasPrefix(s.From, "https://") {
		return errors.New("proxy selection applies only to HTTP(S) sources")
	}
	selection := strings.TrimPrefix(fields[1], "-proxy=")
	if selection == "" || len(fields) != 2 {
		return errors.New("expected a single -proxy=<name> after the list URL")
	}
	s.From, s.Proxy = fields[0], proxyName(selection)

	return nil
}

func newBytesSource(source string) BytesSource {
	switch {
	// Inline definition in YAML (with literal style Block Scalar)
	case strings.ContainsAny(source, "\n"):
		return BytesSource{Type: BytesSourceTypeText, From: source}

	// HTTP(S)
	case strings.HasPrefix(source, "http"):
		return BytesSource{Type: BytesSourceTypeHttp, From: source}

	// Probably path to a local file
	default:
		return BytesSource{Type: BytesSourceTypeFile, From: strings.TrimPrefix(source, "file://")}
	}
}

func NewBytesSources(sources ...string) []BytesSource {
	res := make([]BytesSource, 0, len(sources))

	for _, source := range sources {
		res = append(res, newBytesSource(source))
	}

	return res
}

func TextBytesSource(lines ...string) BytesSource {
	return BytesSource{Type: BytesSourceTypeText, From: inlineList(lines...)}
}

func inlineList(lines ...string) string {
	res := strings.Join(lines, "\n")

	// ensure at least one line ending so it's parsed as an inline block
	res += "\n"

	return res
}
