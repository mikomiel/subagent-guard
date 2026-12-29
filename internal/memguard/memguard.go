// Package memguard enforces /proc/meminfo MemAvailable admission guards and
// worker memory limits.
package memguard

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultPollInterval = 50 * time.Millisecond
	maxMeminfoBytes     = 64 << 10
	cgroupOverheadMB    = 64
)

var (
	// ErrMeminfoUnavailable indicates /proc/meminfo could not be opened or read.
	ErrMeminfoUnavailable = errors.New("meminfo unavailable")
	// ErrMeminfoInvalid indicates /proc/meminfo lacked a valid MemAvailable entry.
	ErrMeminfoInvalid = errors.New("meminfo invalid")
	// ErrInsufficientMemory indicates free memory is below the configured floor.
	ErrInsufficientMemory = errors.New("insufficient available memory")
)

// InsufficientMemoryError reports measured vs required available memory in MiB.
type InsufficientMemoryError struct {
	AvailableMB int
	RequiredMB  int
}

func (e *InsufficientMemoryError) Error() string {
	return fmt.Sprintf("insufficient memory: available %d MiB < required %d MiB", e.AvailableMB, e.RequiredMB)
}

func (e *InsufficientMemoryError) Unwrap() error {
	return ErrInsufficientMemory
}

// ParseMemAvailableMB extracts MemAvailable in MiB from /proc/meminfo content.
func ParseMemAvailableMB(meminfo []byte) (int, error) {
	scanner := bufio.NewScanner(bytes.NewReader(meminfo))
	scanner.Buffer(make([]byte, 0, 1024), maxMeminfoBytes+1)

	found := false
	var valueKB int64
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		rest, ok := strings.CutPrefix(line, "MemAvailable:")
		if !ok {
			continue
		}
		if found {
			return 0, fmt.Errorf("%w: duplicate MemAvailable entry", ErrMeminfoInvalid)
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("%w: unexpected MemAvailable format", ErrMeminfoInvalid)
		}
		v, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("%w: invalid MemAvailable value", ErrMeminfoInvalid)
		}
		valueKB = v
		found = true
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("%w: scan meminfo: %v", ErrMeminfoInvalid, err)
	}
	if !found {
		return 0, fmt.Errorf("%w: missing MemAvailable", ErrMeminfoInvalid)
	}
	mb := valueKB / 1024
	if mb > math.MaxInt {
		return 0, fmt.Errorf("%w: MemAvailable overflow", ErrMeminfoInvalid)
	}
	return int(mb), nil
}

// DefaultMeminfoReader reads /proc/meminfo with a 64 KiB cap.
func DefaultMeminfoReader() (data []byte, err error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMeminfoUnavailable, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("%w: close meminfo: %v", ErrMeminfoUnavailable, cerr)
		}
	}()

	data, err = io.ReadAll(io.LimitReader(f, maxMeminfoBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMeminfoUnavailable, err)
	}
	if len(data) > maxMeminfoBytes {
		return nil, fmt.Errorf("%w: meminfo exceeds %d bytes", ErrMeminfoInvalid, maxMeminfoBytes)
	}
	return data, nil
}

// Guard checks MemAvailable headroom against a floor plus active reserves.
type Guard struct {
	MinAvailableMB int
	PollInterval   time.Duration
	ReadMeminfo    func() ([]byte, error)
}

// Check measures MemAvailable and fails closed if below MinAvailableMB + reservedMB.
func (g *Guard) Check(reservedMB int) (int, error) {
	if g == nil {
		return 0, fmt.Errorf("%w: guard is nil", ErrMeminfoUnavailable)
	}
	if g.MinAvailableMB < 0 || reservedMB < 0 {
		return 0, fmt.Errorf("%w: memory thresholds must not be negative", ErrMeminfoInvalid)
	}
	if g.MinAvailableMB > math.MaxInt-reservedMB {
		return 0, fmt.Errorf("%w: required memory overflow", ErrMeminfoInvalid)
	}
	reader := g.ReadMeminfo
	if reader == nil {
		reader = DefaultMeminfoReader
	}
	raw, err := reader()
	if err != nil {
		return 0, err
	}
	availableMB, err := ParseMemAvailableMB(raw)
	if err != nil {
		return 0, err
	}
	requiredMB := g.MinAvailableMB + reservedMB
	if availableMB < requiredMB {
		return availableMB, &InsufficientMemoryError{
			AvailableMB: availableMB,
			RequiredMB:  requiredMB,
		}
	}
	return availableMB, nil
}

// Admit checks headroom immediately when wait is false, or polls until headroom
// recovers or ctx is cancelled when wait is true.
func (g *Guard) Admit(ctx context.Context, reservedMB int, wait bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	avail, err := g.Check(reservedMB)
	if err == nil || !wait || !errors.Is(err, ErrInsufficientMemory) {
		return avail, err
	}

	interval := g.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return avail, ctx.Err()
		case <-timer.C:
			avail, err = g.Check(reservedMB)
			if err == nil || !errors.Is(err, ErrInsufficientMemory) {
				return avail, err
			}
			timer.Reset(interval)
		}
	}
}

// ApplyNodeOptions replaces any existing --max-old-space-size setting in
// NODE_OPTIONS while preserving other tokens, and deduplicates NODE_OPTIONS.
func ApplyNodeOptions(env []string, maxHeapMB int) []string {
	out := make([]string, 0, len(env)+1)
	tokens := make([]string, 0, 4)

	for _, entry := range env {
		val, ok := strings.CutPrefix(entry, "NODE_OPTIONS=")
		if !ok {
			out = append(out, entry)
			continue
		}
		fields := strings.Fields(val)
		for i := 0; i < len(fields); i++ {
			tok := fields[i]
			if tok == "--max-old-space-size" {
				if i+1 < len(fields) {
					i++
				}
				continue
			}
			if strings.HasPrefix(tok, "--max-old-space-size=") {
				continue
			}
			tokens = append(tokens, tok)
		}
	}

	if maxHeapMB > 0 {
		tokens = append(tokens, fmt.Sprintf("--max-old-space-size=%d", maxHeapMB))
	}
	if len(tokens) > 0 {
		out = append(out, "NODE_OPTIONS="+strings.Join(tokens, " "))
	}
	return out
}

// WrapCgroupMemoryMax prepends a systemd-run user scope enforcing MemoryMax.
func WrapCgroupMemoryMax(argv []string, maxHeapMB int) []string {
	if maxHeapMB < 0 {
		maxHeapMB = 0
	}
	limitMB := maxHeapMB + cgroupOverheadMB
	wrapped := make([]string, 0, 8+len(argv))
	wrapped = append(
		wrapped,
		"systemd-run",
		"--user",
		"--scope",
		"--quiet",
		"-p",
		fmt.Sprintf("MemoryMax=%dM", limitMB),
		"--",
	)
	wrapped = append(wrapped, argv...)
	return wrapped
}

// LinuxMeminfoSupported reports whether DefaultMeminfoReader targets Linux.
func LinuxMeminfoSupported() bool {
	return runtime.GOOS == "linux"
}
