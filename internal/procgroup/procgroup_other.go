//go:build !unix

// Package procgroup runs a command in its own POSIX session and proves that
// its process group has exited before returning.
package procgroup

import (
	"errors"
	"os/exec"
	"time"
)

// Supported reports whether Run can run a command on this platform.
const Supported = false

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

// Run requires POSIX process groups and is unsupported on this platform.
func Run(*exec.Cmd, time.Duration) (Result, error) {
	return Result{ExitCode: -1, ExitState: ExitUnproven}, errors.ErrUnsupported
}
