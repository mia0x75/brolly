//go:build linux

package main

import (
	"os"
	"time"
	_ "time/tzdata"

	_ "github.com/breml/rootcerts"
)

//nolint:gochecknoinits
func init() {
	setLocaltime()
}

// Prefer an explicit valid TZ, falling back to the host timezone.
func setLocaltime() {
	if tz := os.Getenv("TZ"); tz != "" {
		if t, err := time.LoadLocation(tz); err == nil {
			time.Local = t

			return
		}
	}

	if lt, err := os.ReadFile("/etc/localtime"); err == nil {
		if t, err := time.LoadLocationFromTZData("", lt); err == nil {
			time.Local = t

			return
		}
	}
}
