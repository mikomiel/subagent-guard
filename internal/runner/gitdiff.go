package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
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
	GitRepo      bool     `json:"git_repo"`
	ChangedPaths []string `json:"changed_paths"`
	DiffStat     string   `json:"diff_stat"`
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

// ObserveWorkspace runs bounded read-only Git status and shortstat commands.
func ObserveWorkspace(ctx context.Context, dir string) WorkspaceDiff {
	if !procgroup.Supported || strings.TrimSpace(dir) == "" {
		return emptyWorkspaceDiff()
	}
	statusOut, ok := runReadOnlyGit(ctx, dir, "status", "--porcelain=v1", "-z", "-uall")
	if !ok {
		return emptyWorkspaceDiff()
	}
	paths := parsePorcelainZ(statusOut)
	stat := ""
	if statOut, statOK := runReadOnlyGit(ctx, dir, "diff", "--shortstat"); statOK {
		stat = strings.TrimSpace(string(statOut))
	}
	return WorkspaceDiff{
		GitRepo:      true,
		ChangedPaths: paths,
		DiffStat:     stat,
	}
}

// DiffWorkspace returns paths newly dirty in after compared to before.
func DiffWorkspace(before, after WorkspaceDiff) WorkspaceDiff {
	if !after.GitRepo {
		return emptyWorkspaceDiff()
	}
	if !before.GitRepo {
		paths := normalizePaths(after.ChangedPaths)
		return WorkspaceDiff{
			GitRepo:      true,
			ChangedPaths: paths,
			DiffStat:     after.DiffStat,
		}
	}
	seenBefore := make(map[string]struct{}, len(before.ChangedPaths))
	for _, p := range before.ChangedPaths {
		seenBefore[p] = struct{}{}
	}
	added := make([]string, 0)
	for _, p := range normalizePaths(after.ChangedPaths) {
		if _, existed := seenBefore[p]; !existed {
			added = append(added, p)
		}
	}
	return WorkspaceDiff{
		GitRepo:      true,
		ChangedPaths: added,
		DiffStat:     after.DiffStat,
	}
}

func runReadOnlyGit(parent context.Context, dir string, args ...string) ([]byte, bool) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(parent, gitObserveTimeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-C", dir)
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
		"GIT_TERMINAL_PROMPT=0",
	}

	stdout := &cappedWriter{max: gitMaxOutputBytes}
	stderr := &cappedWriter{max: 8192}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	res, err := procgroup.Run(cmd, 500*time.Millisecond)
	if err != nil || res.ExitCode != 0 || stdout.Truncated() {
		return nil, false
	}
	return stdout.Bytes(), true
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
		path := string(rec[3:])
		if path != "" {
			paths = append(paths, path)
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(parts) {
				i++
				if oldPath := string(parts[i]); oldPath != "" {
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
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}
