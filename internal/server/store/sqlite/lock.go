package sqlite

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// LockFile is the name of the data directory lock file.
const LockFile = "nex.lock"

// ErrLocked means another process holds the data directory lock.
var ErrLocked = errors.New("data directory is in use by another process (is nex-server running?)")

// DirLock is an exclusive advisory lock on a data directory, held by a
// running nex-server and by restore. Other tools (nexctl, online backups)
// don't take it: SQLite coordinates their access to the files.
type DirLock struct{ f *os.File }

// LockDir takes the lock on dir without waiting. It returns an error wrapping
// ErrLocked when another process (or another DirLock in this one) holds it.
// The lock is released by Unlock or when the process exits.
func LockDir(dir string) (*DirLock, error) {
	f, err := os.OpenFile(filepath.Join(dir, LockFile), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the data directory
	if err != nil {
		return nil, fmt.Errorf("lock data directory: %w", err)
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return &DirLock{f: f}, nil
}

// Unlock releases the lock.
func (l *DirLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := errors.Join(unlockFile(l.f), l.f.Close())
	l.f = nil
	return err
}
