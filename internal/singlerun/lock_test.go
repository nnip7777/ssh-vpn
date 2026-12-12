package singlerun

import (
	"path/filepath"
	"testing"
)

func TestAcquireExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lock")

	release, err := Acquire(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	// Second acquire must fail — flock conflicts across different fds even
	// within the same process.
	if _, err := Acquire(path); err == nil {
		release()
		t.Fatal("second acquire succeeded, want error")
	}

	release()

	// After release the lock is free again (stale-lock recovery: flock dies
	// with the process, so this also covers crash → restart).
	release2, err := Acquire(path)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	release2()
}
