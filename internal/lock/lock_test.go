//go:build unix

package lock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestTryAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outpost", "lock")
	a, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	// flock is per open file description, so a second open in the same
	// process contends too — which is what lets one process test this.
	if _, err := TryAcquire(path); !errors.Is(err, ErrBusy) {
		t.Fatalf("second acquire: %v", err)
	}
	a.Release()
	a.Release() // idempotent
	b, err := TryAcquire(path)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	b.Release()
}

// TestLockAcrossProcesses: a lock held here blocks a child process.
func TestLockAcrossProcesses(t *testing.T) {
	if os.Getenv("OUTPOST_LOCK_CHILD") != "" {
		_, err := TryAcquire(os.Getenv("OUTPOST_LOCK_CHILD"))
		if errors.Is(err, ErrBusy) {
			os.Exit(3)
		}
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "lock")
	l, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	cmd := exec.Command(os.Args[0], "-test.run=TestLockAcrossProcesses")
	cmd.Env = append(os.Environ(), "OUTPOST_LOCK_CHILD="+path)
	err = cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("child should have seen the lock busy: %v", err)
	}
}
