//go:build unix && !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package main

import "os"

// lockFile does nothing here: this platform has no flock. Two daemons on one
// folder are not detected.
func lockFile(f *os.File) error { return nil }
