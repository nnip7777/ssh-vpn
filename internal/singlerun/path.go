package singlerun

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultPath returns the per-user lock file location
// (e.g. ~/Library/Application Support/ssh-vpn/client.lock on macOS,
// ~/.config/ssh-vpn/client.lock on Linux). Falls back to the temp dir when
// the user config dir is unavailable. Note: under sudo HOME=/var/root, so the
// default resolves into root's profile — use Resolve with an explicit
// client.yaml lock_path to pin the location.
func DefaultPath() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "ssh-vpn", "client.lock")
	}
	return filepath.Join(os.TempDir(), "ssh-vpn-client.lock")
}

// Resolve returns the effective lock path: the configured value from
// client.yaml (lock_path, with leading ~/ expanded) when set, otherwise
// DefaultPath(). Called at startup by both client entrypoints.
func Resolve(configured string) string {
	p := strings.TrimSpace(configured)
	if p == "" {
		return DefaultPath()
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, strings.TrimPrefix(p, "~/"))
		}
	}
	return p
}
