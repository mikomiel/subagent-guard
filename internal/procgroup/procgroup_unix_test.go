//go:build unix

package procgroup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func isGone(pid int) bool {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return true
	}
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if i := bytes.LastIndexByte(raw, ')'); i >= 0 && i+2 < len(raw) && raw[i+2] == 'Z' {
				return true
			}
		}
	}
	return false
}

func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); !isGone(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("process %d still runs", pid)
		}
	}
}

func TestNormalAndNonZeroExit(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	res, err := Run(cmd, time.Second)
	if err != nil || res.Stopped || res.ExitCode != 0 || res.ExitState != ExitProven {
		t.Fatalf("exit 0: res=%+v err=%v", res, err)
	}

	cmd7 := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 7")
	res7, err7 := Run(cmd7, time.Second)
	if err7 == nil || res7.Stopped || res7.ExitCode != 7 || res7.ExitState != ExitProven {
		t.Fatalf("exit 7: res=%+v err=%v", res7, err7)
	}
}

func TestCancelGroupESRCHAndTermIgnoringChild(t *testing.T) {
	t.Parallel()

	var deadline time.Time
	err := cancelGroup(func(syscall.Signal) error { return syscall.ESRCH }, time.Second, &deadline)
	if !errors.Is(err, os.ErrProcessDone) || !deadline.IsZero() {
		t.Fatalf("ESRCH: err=%v, deadline=%v", err, deadline)
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c",
		`trap '' TERM; echo $$ >"$0.new"; mv "$0.new" "$0"; exec sleep 60`, pidFile)

	go func() {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if _, statErr := os.Stat(pidFile); statErr == nil {
				cancel()
				return
			}
		}
		cancel()
	}()

	res, runErr := Run(cmd, 150*time.Millisecond)
	if runErr == nil || !res.Stopped || res.ExitState != ExitProven {
		t.Fatalf("cancel term-ignoring child: res=%+v err=%v", res, runErr)
	}
	waitGone(t, pidFile)
}

func TestRunIOWriterLeftoverChild(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "child")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`(trap '' TERM; exec sleep 60) & echo $! >"$0.new"; mv "$0.new" "$0"; echo ok`, pidFile)
	var out bytes.Buffer
	cmd.Stdout = &out
	const grace = 2 * time.Second
	start := time.Now()
	res, err := Run(cmd, grace)
	took := time.Since(start)
	if err != nil || res.Stopped || res.ExitCode != 0 || res.ExitState != ExitProven || strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("res=%+v err=%v out=%q took=%v", res, err, out.String(), took)
	}
	if took >= grace/2 {
		t.Errorf("Run waited %v (grace=%v) before killing leftover child", took, grace)
	}
	waitGone(t, pidFile)
}

type serialWriter struct {
	busy atomic.Bool
	race atomic.Bool
	buf  bytes.Buffer
}

func (w *serialWriter) Write(p []byte) (int, error) {
	if !w.busy.CompareAndSwap(false, true) {
		w.race.Store(true)
	}
	time.Sleep(2 * time.Millisecond)
	n, err := w.buf.Write(p)
	w.busy.Store(false)
	return n, err
}

func TestRunAliasedStdoutStderr(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`i=0; while [ "$i" -lt 10 ]; do echo "out-$i"; echo "err-$i" >&2; i=$((i+1)); done`)
	var out serialWriter
	cmd.Stdout, cmd.Stderr = &out, &out
	res, err := Run(cmd, time.Second)
	if err != nil || res.Stopped || res.ExitState != ExitProven || out.race.Load() {
		t.Fatalf("res=%+v err=%v race=%t", res, err, out.race.Load())
	}
	text := out.buf.String()
	if !strings.Contains(text, "out-0\n") || !strings.Contains(text, "out-9\n") ||
		!strings.Contains(text, "err-0\n") || !strings.Contains(text, "err-9\n") {
		t.Fatalf("missing output: %q", text)
	}
}

func TestRunIOWriterEscapedChild(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs setsid")
	}
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "child")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`setsid sh -c 'echo $$ >"$0.new"; mv "$0.new" "$0"; exec sleep 60' "$0" &
		while [ ! -e "$0" ]; do sleep 0.01; done; echo ok`, pidFile)
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	var out bytes.Buffer
	cmd.Stdout = &out
	const grace = 200 * time.Millisecond
	start := time.Now()
	res, err := Run(cmd, grace)
	took := time.Since(start)
	if res.Stopped || res.ExitState != ExitUnproven || !errors.Is(err, exec.ErrWaitDelay) || strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("res=%+v err=%v out=%q took=%v", res, err, out.String(), took)
	}
	if took < grace || took > grace+2*time.Second {
		t.Errorf("Run took %v, expected roughly %v", took, grace)
	}
}

func TestHelperSameSessionNewPgrp(t *testing.T) {
	if os.Getenv("SUBAGENT_GUARD_PROCGROUP_HELPER") != "1" {
		return
	}
	if err := syscall.Setpgid(0, 0); err != nil {
		t.Fatalf("setpgid: %v", err)
	}
	signal.Ignore(syscall.SIGTERM)
	pid := os.Getpid()
	pgid := syscall.Getpgrp()
	pidFile := os.Getenv("SUBAGENT_GUARD_HELPER_PIDFILE")
	tmp := pidFile + ".new"
	data := []byte(strconv.Itoa(pid) + " " + strconv.Itoa(pgid) + "\n")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatalf("write helper pidfile: %v", err)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		t.Fatalf("rename helper pidfile: %v", err)
	}
	time.Sleep(60 * time.Second)
}

func TestRunKillsSameSessionDifferentPgrp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc session scan")
	}
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`SUBAGENT_GUARD_PROCGROUP_HELPER=1 SUBAGENT_GUARD_HELPER_PIDFILE="$1" "$0" -test.run=^TestHelperSameSessionNewPgrp$ >/dev/null 2>&1 &
		while [ ! -e "$1" ]; do sleep 0.01; done; echo ok`, os.Args[0], pidFile)
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			parts := strings.Fields(string(raw))
			if len(parts) >= 1 {
				if pid, err := strconv.Atoi(parts[0]); err == nil {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	var out bytes.Buffer
	cmd.Stdout = &out
	res, err := Run(cmd, 2*time.Second)
	if err != nil || res.Stopped || res.ExitCode != 0 || res.ExitState != ExitProven || strings.TrimSpace(out.String()) != "ok" {
		t.Fatalf("res=%+v err=%v out=%q", res, err, out.String())
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Fields(string(raw))
	if len(parts) != 2 {
		t.Fatalf("unexpected helper pidfile content %q", string(raw))
	}
	helperPID, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	helperPGID, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	if helperPGID != helperPID {
		t.Fatalf("helper did not enter its own process group: pid=%d pgid=%d", helperPID, helperPGID)
	}
	for end := time.Now().Add(5 * time.Second); !isGone(helperPID); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("same-session helper %d (pgid %d) still runs", helperPID, helperPGID)
		}
	}
}
