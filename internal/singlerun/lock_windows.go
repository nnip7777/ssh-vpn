//go:build windows

// Package singlerun guarantees a single running client instance (windows
// variant: O_EXCL pidfile — flock semantics differ; a stale file after a
// crash must be deleted manually, the error message says so).
package singlerun

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func Acquire(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("singlerun: mkdir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if os.IsExist(err) {
			pid := ""
			if b, rerr := os.ReadFile(path); rerr == nil {
				pid = strings.TrimSpace(string(b))
			}
			if pid != "" {
				if _, cerr := strconv.Atoi(pid); cerr == nil {
					return nil, fmt.Errorf("another client instance is already running (pid %s) — quit it first; if it is not running, delete %s", pid, path)
				}
			}
			return nil, fmt.Errorf("stale lock file %s (process not running) — delete it and retry", path)
		}
		return nil, fmt.Errorf("singlerun: open lock: %w", err)
	}
	fmt.Fprintf(f, "%d", os.Getpid())
	f.Close()
	return func() { os.Remove(path) }, nil
}
