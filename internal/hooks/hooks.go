// Package hooks executes generic operator-configured pre_start and post_exit
// lifecycle hooks with structured JSON payloads on stdin.
package hooks

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
)

const (
	StatusNone       = "none"
	StatusPassed     = "passed"
	StatusFailed     = "failed"
	StatusHeldUnprov = "held_unproven_exit"

	maxHookOutputBytes = 16 << 10
	defaultHookGrace   = 500 * time.Millisecond
)

// ErrHookFailed indicates a configured lifecycle hook failed, timed out, or
// did not prove clean process-group exit.
var ErrHookFailed = errors.New("hook failed")

// PreStartEvent is sent on stdin to the configured pre_start hook.
type PreStartEvent struct {
	Event    string   `json:"event"`
	RunID    string   `json:"run_id"`
	Role     string   `json:"role"`
	Backend  string   `json:"backend"`
	Workdir  string   `json:"workdir"`
	Readonly bool     `json:"readonly"`
	Tools    []string `json:"tools"`
}

// PostExitEvent is sent on stdin to the configured post_exit hook.
type PostExitEvent struct {
	Event        string              `json:"event"`
	RunID        string              `json:"run_id"`
	Role         string              `json:"role"`
	Backend      string              `json:"backend"`
	Workdir      string              `json:"workdir"`
	Readonly     bool                `json:"readonly"`
	State        string              `json:"state"`
	ExitCode     int                 `json:"exit_code"`
	ExitState    procgroup.ExitState `json:"exit_state"`
	Stopped      bool                `json:"stopped"`
	TeardownHeld bool                `json:"teardown_held"`
	ChangedPaths []string            `json:"changed_paths"`
	DiffStat     string              `json:"diff_stat"`
}

// Runner executes configured lifecycle hooks without invoking a shell.
type Runner struct {
	Config config.HooksConfig
	Grace  time.Duration
}

// RunPreStart invokes Config.PreStart if configured.
func (r *Runner) RunPreStart(ctx context.Context, ev PreStartEvent) (string, error) {
	if r == nil || r.Config.PreStart == "" {
		return StatusNone, nil
	}
	ev.Event = "pre_start"
	if ev.Tools == nil {
		ev.Tools = []string{}
	}
	payload, err := jsonv2.Marshal(ev)
	if err != nil {
		return StatusFailed, fmt.Errorf("%w: pre_start encode payload: %v", ErrHookFailed, err)
	}
	payload = append(payload, '\n')
	if err := r.execHook(ctx, "pre_start", r.Config.PreStart, payload); err != nil {
		return StatusFailed, err
	}
	return StatusPassed, nil
}

// RunPostExit invokes Config.PostExit if configured.
func (r *Runner) RunPostExit(ctx context.Context, ev PostExitEvent) (string, error) {
	if r == nil || r.Config.PostExit == "" {
		return StatusNone, nil
	}
	ev.Event = "post_exit"
	if ev.ChangedPaths == nil {
		ev.ChangedPaths = []string{}
	}
	payload, err := jsonv2.Marshal(ev)
	if err != nil {
		return StatusFailed, fmt.Errorf("%w: post_exit encode payload: %v", ErrHookFailed, err)
	}
	payload = append(payload, '\n')
	if err := r.execHook(ctx, "post_exit", r.Config.PostExit, payload); err != nil {
		return StatusFailed, err
	}
	return StatusPassed, nil
}

func (r *Runner) execHook(parent context.Context, name, path string, payload []byte) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		return fmt.Errorf("%w: %s path must be absolute", ErrHookFailed, name)
	}
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s path is not a regular file", ErrHookFailed, name)
	}

	timeoutS := r.Config.TimeoutS
	if timeoutS <= 0 {
		timeoutS = config.DefaultHookTimeoutS
	}
	grace := r.Grace
	if grace <= 0 {
		grace = defaultHookGrace
	}

	ctx, cancel := context.WithTimeout(parent, time.Duration(timeoutS)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, path)
	cmd.Stdin = bytes.NewReader(payload)
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	cmd.Env = []string{
		"PATH=" + pathEnv,
		"TMPDIR=" + os.TempDir(),
		"LC_ALL=C",
	}

	stdout := &boundedBuffer{max: maxHookOutputBytes}
	stderr := &boundedBuffer{max: maxHookOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	res, err := procgroup.Run(cmd, grace)
	if res.ExitState != procgroup.ExitProven || err != nil || res.ExitCode != 0 {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("%w: %s exit=%d state=%s: %s", ErrHookFailed, name, res.ExitCode, res.ExitState, detail)
		}
		if err != nil {
			return fmt.Errorf("%w: %s exit=%d state=%s: %v", ErrHookFailed, name, res.ExitCode, res.ExitState, err)
		}
		return fmt.Errorf("%w: %s exit=%d state=%s", ErrHookFailed, name, res.ExitCode, res.ExitState)
	}
	return nil
}

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.ToValidUTF8(b.buf.String(), "\uFFFD")
}
