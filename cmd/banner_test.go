package cmd

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBannerLinesAlignment(t *testing.T) {
	for _, version := range []string{
		"v0.37.0",
		"v0.37.0-223-gfe6e01e6",
		strings.Repeat("long-version-", 12),
	} {
		t.Run(version, func(t *testing.T) {
			const buildTime = "20261204-204746"
			lines := bannerLines(version, buildTime)
			if len(lines) != 11 {
				t.Fatalf("got %d banner lines, want 11", len(lines))
			}
			width := utf8.RuneCountInString(lines[0])
			for index, line := range lines {
				if got := utf8.RuneCountInString(line); got != width {
					t.Errorf("line %d has width %d, want %d: %q", index, got, width, line)
				}
				if index > 0 && index < len(lines)-1 && (!strings.HasPrefix(line, "|") || !strings.HasSuffix(line, "|")) {
					t.Errorf("line %d has no aligned borders: %q", index, line)
				}
			}
			if lines[0] != lines[len(lines)-1] {
				t.Error("top and bottom borders differ")
			}
			metadata := lines[len(lines)-2]
			if !strings.Contains(metadata, version) || !strings.Contains(metadata, buildTime) {
				t.Errorf("version or build time was truncated: %q", metadata)
			}
			if len(version) < 30 && width != 63 {
				t.Errorf("normal banner width is %d, want 63", width)
			}
		})
	}
}
