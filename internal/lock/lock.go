// Package lock provides exclusive, non-blocking, per-workspace locks.
//
// It uses flock(2): the kernel releases the lock when the process exits,
// even after a crash or kill -9, so there are no stale lock files to clean
// up (unlike PID files).
package lock

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("another rewind operation is running in this workspace")

// Lock is a held lock.
type Lock struct {
	f *os.File
}

// Acquire takes an exclusive lock on path, creating it if needed. It fails
// immediately with ErrLocked rather than waiting.
func Acquire(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// Release unlocks. The lock file is left in place; deleting it would race
// with another process that has opened it but not yet locked it.
func (l *Lock) Release() error {
	return l.f.Close() // closing the descriptor releases the flock
}
