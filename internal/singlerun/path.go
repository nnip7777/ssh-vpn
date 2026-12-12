package singlerun

import (
	"os"
	"path/filepath"
)

// DefaultPath returns the per-user lock file location
// (e.g. ~/Library/Application Support/ssh-vpn/client.lock on macOS,
// ~/.config/ssh-vpn/client.lock on Linux). Falls back to the temp dir when
// the user config dir is unavailable.
func DefaultPath() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "ssh-vpn", "client.lock")
	}
	return filepath.Join(os.TempDir(), "ssh-vpn-client.lock")
}
