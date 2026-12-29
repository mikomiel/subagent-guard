package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/subagent-guard/internal/procgroup"
)

const (
	gitObserveTimeout = 5 * time.Second
	gitMaxOutputBytes = 256 << 10
)

// WorkspaceDiff captures bounded supervisor-observed Git status in a workdir.
type WorkspaceDiff struct {
	GitRepo          bool     `json:"git_repo"`
	ChangedPaths     []string `json:"changed_paths"`
	DiffStat         string   `json:"diff_stat"`
	ObservationError string   `json:"observation_error,omitzero"`
}

func emptyWorkspaceDiff() WorkspaceDiff {
	return WorkspaceDiff{ChangedPaths: []string{}}
}

type cappedWriter struct {
	mu        sync.Mutex
	max       int
	buf       bytes.Buffer
	truncated bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	rem := w.max - w.buf.Len()
	if rem <= 0 {
		w.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		w.buf.Write(p[:rem])
		w.truncated = true
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func (w *cappedWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.buf.Bytes())
}

func (w *cappedWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated
}

type gitOutcome struct {
	stdout    []byte
	stderr    []byte
	exitCode  int
	truncated bool
	timedOut  bool
	err       error
}

// ObserveWorkspace runs bounded read-only Git status and shortstat commands
// with untrusted repository-local hooks, monitors, pagers, and diff drivers disabled.
func ObserveWorkspace(ctx context.Context, dir string) WorkspaceDiff {
	if !procgroup.Supported || strings.TrimSpace(dir) == "" {
		return emptyWorkspaceDiff()
	}
	status := runReadOnlyGit(ctx, dir, "status", "--porcelain=v1", "-z", "-uall")
	if status.truncated {
		return WorkspaceDiff{
			GitRepo:          true,
			ChangedPaths:     []string{},
			ObservationError: "git status output truncated",
		}
	}
	if status.err != nil || status.exitCode != 0 {
		if errors.Is(status.err, exec.ErrNotFound) {
			return emptyWorkspaceDiff()
		}
		if !status.timedOut && bytes.Contains(bytes.ToLower(status.stderr), []byte("not a git repository")) {
			return emptyWorkspaceDiff()
		}
		if status.timedOut {
			return WorkspaceDiff{
				GitRepo:          hasGitEntry(dir),
				ChangedPaths:     []string{},
				ObservationError: "git status timed out",
			}
		}
		if hasGitEntry(dir) {
			return WorkspaceDiff{
				GitRepo:          true,
				ChangedPaths:     []string{},
				ObservationError: "git status observation failed",
			}
		}
		return emptyWorkspaceDiff()
	}

	paths := parsePorcelainZ(status.stdout)
	diff := runReadOnlyGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--shortstat")
	stat := ""
	obsErr := ""
	switch {
	case diff.truncated:
		obsErr = "git diff output truncated"
	case diff.timedOut:
		obsErr = "git diff timed out"
	case diff.err != nil || diff.exitCode != 0:
		obsErr = "git diff observation failed"
	default:
		stat = sanitizeUTF8(strings.TrimSpace(string(diff.stdout)))
	}
	return WorkspaceDiff{
		GitRepo:          true,
		ChangedPaths:     paths,
		DiffStat:         stat,
		ObservationError: sanitizeUTF8(obsErr),
	}
}

// DiffWorkspace returns paths newly dirty in after compared to before while
// preserving observation failures on repositories seen as Git repos at baseline.
func DiffWorkspace(before, after WorkspaceDiff) WorkspaceDiff {
	if !after.GitRepo {
		if before.GitRepo {
			obsErr := after.ObservationError
			if obsErr == "" {
				obsErr = "post-run git observation failed"
			}
			return WorkspaceDiff{
				GitRepo:          true,
				ChangedPaths:     []string{},
				ObservationError: sanitizeUTF8(obsErr),
			}
		}
		return WorkspaceDiff{
			GitRepo:          false,
			ChangedPaths:     []string{},
			ObservationError: sanitizeUTF8(after.ObservationError),
		}
	}
	obsErr := after.ObservationError
	if obsErr == "" {
		obsErr = before.ObservationError
	}
	if !before.GitRepo {
		return WorkspaceDiff{
			GitRepo:          true,
			ChangedPaths:     normalizePaths(after.ChangedPaths),
			DiffStat:         sanitizeUTF8(after.DiffStat),
			ObservationError: sanitizeUTF8(obsErr),
		}
	}
	seenBefore := make(map[string]struct{}, len(before.ChangedPaths))
	for _, p := range before.ChangedPaths {
		seenBefore[sanitizeUTF8(p)] = struct{}{}
	}
	added := make([]string, 0)
	for _, p := range normalizePaths(after.ChangedPaths) {
		if _, existed := seenBefore[p]; !existed {
			added = append(added, p)
		}
	}
	return WorkspaceDiff{
		GitRepo:          true,
		ChangedPaths:     added,
		DiffStat:         sanitizeUTF8(after.DiffStat),
		ObservationError: sanitizeUTF8(obsErr),
	}
}

func hasGitEntry(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func runReadOnlyGit(parent context.Context, dir string, args ...string) gitOutcome {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return gitOutcome{exitCode: -1, err: err}
	}
	ctx, cancel := context.WithTimeout(parent, gitObserveTimeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+20)
	fullArgs = append(
		fullArgs,
		"--no-optional-locks",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "diff.external=",
		"-c", "core.pager=cat",
		"-c", "safe.bareRepository=explicit",
		"-c", "core.quotePath=false",
		"-c", "core.attributesFile="+os.DevNull,
		"-c", "diff.textconv=",
		"-C", dir,
	)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, gitPath, fullArgs...)
	cmd.Stdin = nil
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	cmd.Env = []string{
		"PATH=" + pathEnv,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
	}

	stdout := &cappedWriter{max: gitMaxOutputBytes}
	stderr := &cappedWriter{max: 8192}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	res, runErr := procgroup.Run(cmd, 500*time.Millisecond)
	return gitOutcome{
		stdout:    stdout.Bytes(),
		stderr:    stderr.Bytes(),
		exitCode:  res.ExitCode,
		truncated: stdout.Truncated(),
		timedOut:  errors.Is(ctx.Err(), context.DeadlineExceeded),
		err:       runErr,
	}
}

func parsePorcelainZ(data []byte) []string {
	parts := bytes.Split(data, []byte{0})
	paths := make([]string, 0)
	for i := 0; i < len(parts); i++ {
		rec := parts[i]
		if len(rec) < 4 {
			continue
		}
		x, y := rec[0], rec[1]
		path := sanitizeUTF8(string(rec[3:]))
		if path != "" {
			paths = append(paths, path)
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(parts) {
				i++
				if oldPath := sanitizeUTF8(string(parts[i])); oldPath != "" {
					paths = append(paths, oldPath)
				}
			}
		}
	}
	return normalizePaths(paths)
}

func normalizePaths(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	for i, p := range in {
		out[i] = sanitizeUTF8(p)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
