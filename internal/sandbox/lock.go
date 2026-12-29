package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// ErrWriterLockHeld indicates another writable run holds the workspace lock.
var ErrWriterLockHeld = errors.New("workspace writer lock is already held")

type lockEntry struct {
	canonDir string
	file     *os.File
	held     bool
	released bool
}

// WriterLocker enforces single-writer exclusion per canonical workspace path
// both in-memory and across processes via non-blocking OS flock lockfiles.
type WriterLocker struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

// NewWriterLocker returns an initialized WriterLocker.
func NewWriterLocker() *WriterLocker {
	return &WriterLocker{entries: make(map[string]*lockEntry)}
}

// LockHandle manages a single writer lock reservation.
type LockHandle struct {
	locker *WriterLocker
	entry  *lockEntry
}

// Acquire acquires an exclusive non-blocking writer lock when readonly is false.
// Readonly runs return a no-op handle without blocking writers or other scouts.
func (l *WriterLocker) Acquire(stateDir, workdir string, readonly bool) (*LockHandle, error) {
	if readonly {
		return &LockHandle{}, nil
	}
	canonDir, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return nil, fmt.Errorf("resolve lock workdir: %w", err)
	}
	canonDir = filepath.Clean(canonDir)

	l.mu.Lock()
	if _, busy := l.entries[canonDir]; busy {
		l.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrWriterLockHeld, canonDir)
	}
	locksDir := filepath.Join(stateDir, "locks")
	if err := os.MkdirAll(locksDir, 0o700); err != nil {
		l.mu.Unlock()
		return nil, fmt.Errorf("create locks directory: %w", err)
	}
	if err := os.Chmod(locksDir, 0o700); err != nil {
		l.mu.Unlock()
		return nil, fmt.Errorf("chmod locks directory: %w", err)
	}

	sum := sha256.Sum256([]byte(canonDir))
	lockPath := filepath.Join(locksDir, hex.EncodeToString(sum[:])+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		l.mu.Unlock()
		return nil, fmt.Errorf("open writer lockfile: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		l.mu.Unlock()
		return nil, fmt.Errorf("chmod writer lockfile: %w", err)
	}
	if err := flockTryExclusive(f); err != nil {
		_ = f.Close()
		l.mu.Unlock()
		if errors.Is(err, ErrWriterLockHeld) {
			return nil, fmt.Errorf("%w: %s", ErrWriterLockHeld, canonDir)
		}
		return nil, fmt.Errorf("lock workspace: %w", err)
	}

	entry := &lockEntry{canonDir: canonDir, file: f}
	l.entries[canonDir] = entry
	l.mu.Unlock()
	return &LockHandle{locker: l, entry: entry}, nil
}

// Release unlocks and frees the workspace lock unless Hold was called.
func (h *LockHandle) Release() error {
	if h == nil || h.locker == nil || h.entry == nil {
		return nil
	}
	l := h.locker
	l.mu.Lock()
	defer l.mu.Unlock()
	if h.entry.released || h.entry.held {
		return nil
	}
	h.entry.released = true
	delete(l.entries, h.entry.canonDir)
	return unlockAndClose(h.entry.file)
}

// Hold keeps the lock reserved in-memory and locked on disk until WriterLocker.Close.
func (h *LockHandle) Hold() {
	if h == nil || h.locker == nil || h.entry == nil {
		return
	}
	h.locker.mu.Lock()
	if !h.entry.released {
		h.entry.held = true
	}
	h.locker.mu.Unlock()
}

// Close releases all remaining active and held locks.
func (l *WriterLocker) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	entries := make([]*lockEntry, 0, len(l.entries))
	for k, e := range l.entries {
		entries = append(entries, e)
		delete(l.entries, k)
	}
	l.mu.Unlock()

	var firstErr error
	for _, e := range entries {
		e.released = true
		if err := unlockAndClose(e.file); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func unlockAndClose(f *os.File) error {
	if f == nil {
		return nil
	}
	uerr := flockUnlock(f)
	cerr := f.Close()
	if uerr != nil {
		return uerr
	}
	return cerr
}
