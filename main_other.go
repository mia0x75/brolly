//go:build !linux

package main

// Other platforms use the system timezone provided by the Go runtime.
func setLocaltime() {}
