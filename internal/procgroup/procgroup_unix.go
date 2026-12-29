//go:build unix

// Package procgroup runs a command in its own POSIX session and proves that
// its process group has exited before returning.
package procgroup

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// Supported reports whether Run can run a command on this platform.
const Supported = true

// ExitState reports whether the process group was proven empty on exit.
type ExitState string

const (
	// ExitProven means the process group returned ESRCH and pipe draining completed.
	ExitProven ExitState = "proven"
	// ExitUnproven means a child or pipe outlived reaping limits.
	ExitUnproven ExitState = "unproven"
)

// Result describes the outcome of one supervised process group run.
type Result struct {
	Stopped   bool
	ExitCode  int
	ExitState ExitState
}

type pipe struct {
	orig io.Writer
	r, w *os.File
	done chan error
}

func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	return ta == tb && ta.Comparable() && a == b
}

func cancelGroup(signal func(syscall.Signal) error, grace time.Duration, deadline *time.Time) error {
	if err := signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		*deadline = time.Now().Add(grace)
		return err
	}
	*deadline = time.Now().Add(grace)
	return nil
}

// Run executes cmd in its own session (setsid) so cancellation signals the
// entire process group (SIGTERM, grace window, then SIGKILL). Leftover group
// members are sent SIGKILL after a normal leader exit too. ExitState is
// ExitProven only when syscall.Kill(-pid, 0) confirms ESRCH and no pipe drain
// hit WaitDelay.
func Run(cmd *exec.Cmd, grace time.Duration) (Result, error) {
	if grace < 0 {
		grace = 0
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	signal := func(s syscall.Signal) error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return syscall.Kill(-cmd.Process.Pid, s)
	}
	var deadline time.Time
	cmd.Cancel = func() error { return cancelGroup(signal, grace, &deadline) }
	cmd.WaitDelay = grace

	origOut, origErr := cmd.Stdout, cmd.Stderr
	defer func() { cmd.Stdout, cmd.Stderr = origOut, origErr }()

	var pipes []*pipe
	closePipes := func() {
		for _, p := range pipes {
			_ = p.w.Close()
			_ = p.r.Close()
		}
	}
	wrap := func(w io.Writer) (*os.File, error) {
		if w == nil {
			return nil, nil
		}
		if f, ok := w.(*os.File); ok {
			return f, nil
		}
		r, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		pipes = append(pipes, &pipe{orig: w, r: r, w: pw, done: make(chan error, 1)})
		return pw, nil
	}

	outFile, err := wrap(origOut)
	if err != nil {
		closePipes()
		return Result{ExitCode: -1, ExitState: ExitUnproven}, err
	}
	if outFile != nil {
		cmd.Stdout = outFile
	}
	if sameWriter(origOut, origErr) {
		if outFile != nil {
			cmd.Stderr = outFile
		}
	} else {
		errFile, err := wrap(origErr)
		if err != nil {
			closePipes()
			return Result{ExitCode: -1, ExitState: ExitUnproven}, err
		}
		if errFile != nil {
			cmd.Stderr = errFile
		}
	}

	if err := cmd.Start(); err != nil {
		closePipes()
		if cmd.Process == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return Result{Stopped: true, ExitCode: -1, ExitState: ExitProven}, err
		}
		return Result{ExitCode: -1, ExitState: ExitUnproven}, err
	}
	for _, p := range pipes {
		_ = p.w.Close()
		go func(p *pipe) {
			_, copyErr := io.Copy(p.orig, p.r)
			p.done <- copyErr
		}(p)
	}

	waitErr := cmd.Wait()
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}

	for !deadline.IsZero() && time.Now().Before(deadline) && signal(0) == nil {
		time.Sleep(10 * time.Millisecond)
	}
	killErr := signal(syscall.SIGKILL)
	pgid := cmd.Process.Pid
	groupGone := isGroupDead(killErr, pgid)
	if !groupGone {
		verifyWait := min(grace, 500*time.Millisecond)
		if verifyWait <= 0 {
			verifyWait = 200 * time.Millisecond
		}
		verifyDeadline := time.Now().Add(verifyWait)
		for {
			if isGroupDead(signal(0), pgid) {
				groupGone = true
				break
			}
			if !time.Now().Before(verifyDeadline) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	drainDeadline := time.Now().Add(grace)
	for _, p := range pipes {
		_ = p.r.SetReadDeadline(drainDeadline)
	}

	waitDelayed := errors.Is(waitErr, exec.ErrWaitDelay)
	var copyErr error
	for _, p := range pipes {
		if cerr := <-p.done; cerr != nil {
			if errors.Is(cerr, os.ErrDeadlineExceeded) {
				cerr = exec.ErrWaitDelay
				waitDelayed = true
			}
			copyErr = cmp.Or(copyErr, cerr)
		}
		_ = p.r.Close()
	}

	exitState := ExitUnproven
	if groupGone && !waitDelayed {
		exitState = ExitProven
	}
	return Result{
		Stopped:   !deadline.IsZero(),
		ExitCode:  exitCode,
		ExitState: exitState,
	}, cmp.Or(waitErr, copyErr)
}

func isGroupDead(sigErr error, pgid int) bool {
	if errors.Is(sigErr, syscall.ESRCH) || errors.Is(sigErr, os.ErrProcessDone) {
		return true
	}
	if sigErr != nil || runtime.GOOS != "linux" {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	target := []byte(strconv.Itoa(pgid))
	for _, entry := range entries {
		name := entry.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		raw, err := os.ReadFile("/proc/" + name + "/stat")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return false
		}
		idx := bytes.LastIndexByte(raw, ')')
		if idx < 0 || idx+1 >= len(raw) {
			return false
		}
		fields := bytes.Fields(raw[idx+1:])
		if len(fields) < 3 {
			return false
		}
		if !bytes.Equal(fields[2], target) {
			continue
		}
		state := string(fields[0])
		if state != "Z" && state != "X" && state != "x" {
			return false
		}
	}
	return true
}
