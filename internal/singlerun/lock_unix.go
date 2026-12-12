//go:build !windows

// Package singlerun guarantees a single running client instance.
//
// Two instances fight over the utun interface and VPN routes: the loser's
// `route add 0.0.0.0/1` fails with "File exists" (was only logged) and its
// traffic blackholes into the winner's tunnel — a symptom that looked like
// "only a reboot helps". The lock is an flock, so it is released
// automatically when the process dies (crash included) — no stale-lock
// recovery needed.
package singlerun

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Acquire takes an exclusive advisory lock at path. On success the returned
// release func unlocks (also released automatically on process exit).
// On failure the error names the pid recorded in the file, if readable.
func Acquire(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("singlerun: mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("singlerun: open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		pid := ""
		if b, rerr := os.ReadFile(path); rerr == nil {
			pid = string(b)
		}
		f.Close()
		if pid != "" {
			return nil, fmt.Errorf("another client instance is already running (pid %s) — quit or kill it first", pid)
		}
		return nil, fmt.Errorf("another client instance is already running — quit or kill it first")
	}
	// Record pid for diagnostics (informational; flock is the real lock).
	f.Truncate(0)
	f.Write([]byte(fmt.Sprintf("%d", os.Getpid())))
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
