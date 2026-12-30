package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const maxHeldMarkerBytes = 64 << 10

// ErrWriterLockHeld indicates another writable run or durable unproven-exit hold
// blocks writes to the canonical workspace directory.
var ErrWriterLockHeld = errors.New("workspace writer lock is already held")

type heldMarker struct {
	RunID   string `json:"run_id"`
	Workdir string `json:"workdir"`
	HeldAt  string `json:"held_at"`
	Reason  string `json:"reason"`
}

type lockEntry struct {
	canonDir string
	heldPath string
	file     *os.File
	held     bool
	released bool
}

// WriterLocker enforces single-writer exclusion per canonical workspace path
// in-memory, across processes via non-blocking OS flock lockfiles, and across
// supervisor restarts via durable .held.json markers written on unproven exits.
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

func lockPaths(stateDir, canonDir string) (lockPath, heldPath string) {
	locksDir := filepath.Join(stateDir, "locks")
	sum := sha256.Sum256([]byte(canonDir))
	key := hex.EncodeToString(sum[:])
	return filepath.Join(locksDir, key+".lock"), filepath.Join(locksDir, key+".held.json")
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
	if err := EnsurePrivateDir(stateDir); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	locksDir := filepath.Join(stateDir, "locks")
	if err := EnsurePrivateDir(locksDir); err != nil {
		l.mu.Unlock()
		return nil, err
	}

	lockPath, heldPath := lockPaths(stateDir, canonDir)
	if _, err := lstatRegularFile(lockPath, "writer lockfile"); err != nil {
		l.mu.Unlock()
		return nil, err
	}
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

	if err := checkHeldMarker(heldPath); err != nil {
		_ = unlockAndClose(f)
		l.mu.Unlock()
		return nil, err
	}

	entry := &lockEntry{canonDir: canonDir, heldPath: heldPath, file: f}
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

// Hold marks the lock held in-memory and writes a durable 0600 .held.json marker
// so future supervisor instances refuse writes until ClearHeld is invoked.
func (h *LockHandle) Hold(runID string) error {
	if h == nil || h.locker == nil || h.entry == nil {
		return nil
	}
	h.locker.mu.Lock()
	if h.entry.released {
		h.locker.mu.Unlock()
		return nil
	}
	h.entry.held = true
	canonDir := h.entry.canonDir
	heldPath := h.entry.heldPath
	h.locker.mu.Unlock()

	marker := heldMarker{
		RunID:   runID,
		Workdir: canonDir,
		HeldAt:  time.Now().UTC().Format(time.RFC3339Nano),
		Reason:  "unproven_exit",
	}
	if err := writeHeldMarkerAtomic(heldPath, marker); err != nil {
		return fmt.Errorf("write held lock marker %s: %w", heldPath, err)
	}
	return nil
}

// ClearHeld removes an operator-acknowledged durable unproven-exit hold marker.
// It refuses when this locker or another process holds an active writer lock,
// and releases a same-locker held reservation so the same Manager can admit new work.
func (l *WriterLocker) ClearHeld(stateDir, workdir string) error {
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return fmt.Errorf("resolve workdir: %w", err)
	}
	canonDir := filepath.Clean(abs)
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		canonDir = filepath.Clean(resolved)
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return fmt.Errorf("resolve lock workdir: %w", rerr)
	}
	lockPath, heldPath := lockPaths(stateDir, canonDir)

	l.mu.Lock()
	defer l.mu.Unlock()

	stateExists, err := CheckExistingPrivateDir(stateDir)
	if err != nil {
		return err
	}
	if !stateExists {
		return nil
	}
	locksExists, err := CheckExistingPrivateDir(filepath.Join(stateDir, "locks"))
	if err != nil {
		return err
	}
	if !locksExists {
		return nil
	}
	if _, err := lstatRegularFile(heldPath, "held lock marker"); err != nil {
		return err
	}

	if e, exists := l.entries[canonDir]; exists {
		if !e.held && !e.released {
			return fmt.Errorf("%w: active writer holds %s", ErrWriterLockHeld, canonDir)
		}
		if e.held && !e.released {
			if err := os.Remove(heldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove held lock marker %s: %w", heldPath, err)
			}
			e.released = true
			delete(l.entries, canonDir)
			return unlockAndClose(e.file)
		}
	}

	lockExists, err := lstatRegularFile(lockPath, "writer lockfile")
	if err != nil {
		return err
	}
	if lockExists {
		f, oerr := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		if oerr != nil {
			return fmt.Errorf("open writer lockfile %s: %w", lockPath, oerr)
		}
		if ferr := flockTryExclusive(f); ferr != nil {
			_ = f.Close()
			if errors.Is(ferr, ErrWriterLockHeld) {
				return fmt.Errorf("%w: %s", ErrWriterLockHeld, canonDir)
			}
			return fmt.Errorf("lock workspace: %w", ferr)
		}
		remErr := os.Remove(heldPath)
		if remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
			_ = unlockAndClose(f)
			return fmt.Errorf("remove held lock marker %s: %w", heldPath, remErr)
		}
		return unlockAndClose(f)
	}

	if err := os.Remove(heldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove held lock marker %s: %w", heldPath, err)
	}
	return nil
}

// Close releases live OS flock fds and in-memory reservations while preserving
// any durable .held.json markers on disk.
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

func lstatRegularFile(path, label string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("lstat %s %s: %w", label, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true, fmt.Errorf("%s %s must not be a symlink", label, path)
	}
	if !info.Mode().IsRegular() {
		return true, fmt.Errorf("%s %s is not a regular file", label, path)
	}
	return true, nil
}

func checkHeldMarker(heldPath string) error {
	info, err := os.Lstat(heldPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("lstat held lock marker %s: %w", heldPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: invalid held lock marker %s", ErrWriterLockHeld, heldPath)
	}
	runID := "unknown"
	if raw, rerr := readFileBoundedDefault(heldPath, maxHeldMarkerBytes); rerr == nil {
		var m heldMarker
		if jerr := jsonv2.Unmarshal(raw, &m); jerr == nil && m.RunID != "" {
			runID = m.RunID
		}
	}
	return fmt.Errorf("%w: unproven exit hold by run %q (marker %s)", ErrWriterLockHeld, runID, heldPath)
}

func writeHeldMarkerAtomic(path string, marker heldMarker) error {
	payload, err := jsonv2.Marshal(marker)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "held-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	keepTmp = true
	return nil
}

func openRetentionLock(stateDir string) (*os.File, bool, error) {
	exists, err := CheckExistingPrivateDir(stateDir)
	if err != nil || !exists {
		return nil, false, err
	}
	locksDir := filepath.Join(stateDir, "locks")
	if err := EnsurePrivateDir(locksDir); err != nil {
		return nil, false, err
	}
	lockPath := filepath.Join(locksDir, "retention.lock")
	if _, err := lstatRegularFile(lockPath, "retention lockfile"); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open retention lockfile: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("chmod retention lockfile: %w", err)
	}
	return f, true, nil
}

// AcquireRetentionReadLock acquires a shared cross-process lock on
// <stateDir>/locks/retention.lock so concurrent disk pruning cannot remove a
// parent run while Continue reads its metadata and session file.
// If stateDir does not exist yet, it returns a no-op release without creating it.
func AcquireRetentionReadLock(stateDir string) (release func(), err error) {
	f, exists, err := openRetentionLock(stateDir)
	if err != nil || !exists {
		return func() {}, err
	}
	if err := flockShared(f); err != nil {
		_ = f.Close()
		if errors.Is(err, errors.ErrUnsupported) {
			return func() {}, nil
		}
		return nil, fmt.Errorf("lock retention read: %w", err)
	}
	return func() { _ = unlockAndClose(f) }, nil
}

// TryAcquireRetentionWriteLock attempts a non-blocking exclusive cross-process
// lock on <stateDir>/locks/retention.lock before pruning finished runs on disk.
// When another process holds the lock, acquired is false with err == nil.
func TryAcquireRetentionWriteLock(stateDir string) (release func(), acquired bool, err error) {
	f, exists, err := openRetentionLock(stateDir)
	if err != nil || !exists {
		return nil, false, err
	}
	if err := flockTryExclusive(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrWriterLockHeld) {
			return nil, false, nil
		}
		if errors.Is(err, errors.ErrUnsupported) {
			return func() {}, true, nil
		}
		return nil, false, fmt.Errorf("lock retention write: %w", err)
	}
	return func() { _ = unlockAndClose(f) }, true, nil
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
