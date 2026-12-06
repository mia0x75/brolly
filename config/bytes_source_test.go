package config

import (
	"strings"
	"testing"
)

func TestBytesSourceTextDisplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"empty", "", ""},
		{"one line", "short", "short"},
		{"trailing newline", "short\n", "short"},
		{"short first line", "short\nsecond", "short..."},
		{"empty first line", "\nsecond", "..."},
		{"blank second line", "short\n\n", "short..."},
		{"long first line", "abcdefghijklmnop\nsecond", "abcdefghijkl..."},
		{"long single line", "abcdefghijklmnop", "abcdefghijkl..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := BytesSource{Type: BytesSourceTypeText, From: tc.text}
			if got := source.String(); got != tc.want {
				t.Fatalf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBytesSourceURLDisplay(t *testing.T) {
	t.Parallel()
	for name, link := range map[string]string{
		"authenticated": "https://MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN&token=MOCK_TOKEN#MOCK_FRAGMENT",
		"invalid query": "https://example.com/list?token=MOCK_TOKEN;invalid=MOCK_TOKEN",
		"invalid URL":   "https://MOCK_USER:MOCK_PASSWORD@example.com/%zz?token=MOCK_TOKEN",
		"opaque URL":    "https:MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN",
		"single slash":  "https:/MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN",
		"missing colon": "https//MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN",
		"extra slash":   "https///MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN",
		"other scheme":  "httpx:MOCK_USER:MOCK_PASSWORD@example.com/list?token=MOCK_TOKEN",
	} {
		t.Run(name, func(t *testing.T) {
			source := NewBytesSources(link)[0]
			if display := source.String(); strings.Contains(display, "MOCK_") {
				t.Fatal("URL display exposes credentials")
			}
			if source.From != link {
				t.Fatal("URL display changed the request URL")
			}
		})
	}
}
