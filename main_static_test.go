//go:build linux

package main

import (
	"os"
	"testing"
	"time"
)

func TestSetLocaltime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tz    string
		unset bool
	}{
		{name: "explicit timezone", tz: "Pacific/Honolulu"},
		{name: "explicit UTC", tz: "UTC"},
		{name: "empty timezone"},
		{name: "unset timezone", unset: true},
		{name: "invalid timezone", tz: "Not/A_Timezone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TZ", tc.tz)
			if tc.unset {
				if err := os.Unsetenv("TZ"); err != nil {
					t.Fatal(err)
				}
			}
			original := time.Local
			t.Cleanup(func() { time.Local = original })

			want, err := time.LoadLocation(tc.tz)
			if tc.tz == "" || err != nil {
				data, readErr := os.ReadFile("/etc/localtime")
				if readErr != nil {
					t.Skipf("host timezone is unavailable: %v", readErr)
				}
				want, err = time.LoadLocationFromTZData("", data)
				if err != nil {
					t.Fatalf("load host timezone: %v", err)
				}
			}

			time.Local = time.FixedZone("sentinel", 1234)
			setLocaltime()
			for _, instant := range []time.Time{
				time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC),
				time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC),
			} {
				if got := instant.In(time.Local); got.Format(time.RFC3339) != instant.In(want).Format(time.RFC3339) {
					t.Errorf("TZ=%q: got %s, want %s", tc.tz, got, instant.In(want))
				}
			}
		})
	}
}
