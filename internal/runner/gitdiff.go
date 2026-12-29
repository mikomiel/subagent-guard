package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/subagent-guard/internal/procgroup"
)

const (
	gitObserveTimeout        = 5 * time.Second
	gitMaxOutputBytes        = 256 << 10
	maxFingerprintPaths      = 4096
	maxFingerprintFileBytes  = 8 << 20
	maxFingerprintTotalBytes = 64 << 20
	maxFingerprintSampleSize = 64 << 10
)

// WorkspaceDiff captures bounded supervisor-observed Git status in a workdir.
type WorkspaceDiff struct {
	GitRepo          bool     `json:"git_repo"`
	ChangedPaths     []string `json:"changed_paths"`
	DiffStat         string   `json:"diff_stat"`
	ObservationError string   `json:"observation_error,omitzero"`
	fingerprints     map[string]string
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

	rawPaths, xyByRaw := parsePorcelainZ(status.stdout)
	diff := runReadOnlyGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--shortstat")
	stat := ""
	obsErr := ""
	switch {
	case diff.truncated:
		obsErr = appendObsErr(obsErr, "git diff output truncated")
	case diff.timedOut:
		obsErr = appendObsErr(obsErr, "git diff timed out")
	case diff.err != nil || diff.exitCode != 0:
		obsErr = appendObsErr(obsErr, "git diff observation failed")
	default:
		stat = sanitizeUTF8(strings.TrimSpace(string(diff.stdout)))
	}

	cachedRaw, cachedErr := observeRawDiff(ctx, dir, "--cached")
	obsErr = appendObsErr(obsErr, cachedErr)

	wtRaw, wtErr := observeRawDiff(ctx, dir)
	obsErr = appendObsErr(obsErr, wtErr)

	allRaws := unionSortedKeys(rawPaths, cachedRaw, wtRaw)
	fingerprints := make(map[string]string, len(allRaws))
	if len(allRaws) > 0 {
		repoRoot, rootErr := observeRepoRoot(ctx, dir)
		obsErr = appendObsErr(obsErr, rootErr)

		root, openErr := os.OpenRoot(repoRoot)
		if openErr != nil {
			obsErr = appendObsErr(obsErr, "workspace root open failed")
		} else {
			defer func() { _ = root.Close() }() // read-only
		}

		remainingBudget := int64(maxFingerprintTotalBytes)
		var (
			pathLimitExceeded  bool
			byteBudgetExceeded bool
			statErrNote        string
		)
		for i, rawPath := range allRaws {
			var wtFP string
			if i >= maxFingerprintPaths {
				wtFP = "wt:omitted:path-limit"
				pathLimitExceeded = true
			} else {
				var over bool
				var serr string
				wtFP, over, serr = fingerprintWorkingTree(root, rawPath, &remainingBudget)
				if over {
					byteBudgetExceeded = true
				}
				if serr != "" && statErrNote == "" {
					statErrNote = serr
				}
			}
			fp := xyByRaw[rawPath] + "\x00" + cachedRaw[rawPath] + "\x00" + wtRaw[rawPath] + "\x00" + wtFP
			key := sanitizeUTF8(rawPath)
			if prev, exists := fingerprints[key]; exists {
				fingerprints[key] = prev + "\x1d" + fp
			} else {
				fingerprints[key] = fp
			}
		}
		if pathLimitExceeded {
			obsErr = appendObsErr(obsErr, "workspace fingerprint path limit reached")
		}
		if byteBudgetExceeded {
			obsErr = appendObsErr(obsErr, "workspace fingerprint byte budget exceeded")
		}
		if statErrNote != "" {
			obsErr = appendObsErr(obsErr, statErrNote)
		}
	}

	return WorkspaceDiff{
		GitRepo:          true,
		ChangedPaths:     normalizePaths(allRaws),
		DiffStat:         stat,
		ObservationError: sanitizeUTF8(obsErr),
		fingerprints:     fingerprints,
	}
}

// DiffWorkspace returns paths newly dirty or modified in after compared to
// before while preserving observation failures on repositories seen as Git repos at baseline.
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
	if before.fingerprints != nil && after.fingerprints != nil {
		changed := make([]string, 0)
		for p, fp := range after.fingerprints {
			if before.fingerprints[p] != fp {
				changed = append(changed, p)
			}
		}
		for p := range before.fingerprints {
			if _, exists := after.fingerprints[p]; !exists {
				changed = append(changed, p)
			}
		}
		return WorkspaceDiff{
			GitRepo:          true,
			ChangedPaths:     normalizePaths(changed),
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

func observeRepoRoot(ctx context.Context, dir string) (string, string) {
	top := runReadOnlyGit(ctx, dir, "rev-parse", "--show-toplevel")
	switch {
	case top.truncated:
		return dir, "git rev-parse output truncated"
	case top.timedOut:
		return dir, "git rev-parse timed out"
	case top.err != nil || top.exitCode != 0:
		return dir, "git rev-parse observation failed"
	default:
		if trimmed := strings.TrimRight(string(top.stdout), "\r\n"); trimmed != "" {
			return trimmed, ""
		}
		return dir, ""
	}
}

func observeRawDiff(ctx context.Context, dir string, extra ...string) (map[string]string, string) {
	args := make([]string, 0, len(extra)+6)
	args = append(args, "diff")
	args = append(args, extra...)
	args = append(args, "--raw", "--no-ext-diff", "--no-textconv", "--no-color", "-z")
	out := runReadOnlyGit(ctx, dir, args...)
	label := "git diff --raw"
	if len(extra) > 0 {
		label = "git diff " + strings.Join(extra, " ") + " --raw"
	}
	switch {
	case out.truncated:
		return nil, label + " output truncated"
	case out.timedOut:
		return nil, label + " timed out"
	case out.err != nil || out.exitCode != 0:
		return nil, label + " observation failed"
	default:
		return parseRawDiffZ(out.stdout), ""
	}
}

func parsePorcelainZ(data []byte) ([]string, map[string]string) {
	parts := bytes.Split(data, []byte{0})
	xyLists := make(map[string][]string)
	for i := 0; i < len(parts); i++ {
		rec := parts[i]
		if len(rec) < 4 {
			continue
		}
		x, y := rec[0], rec[1]
		xy := string([]byte{x, y})
		path := string(rec[3:])
		if path != "" {
			xyLists[path] = append(xyLists[path], xy)
		}
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(parts) {
				i++
				if oldPath := string(parts[i]); oldPath != "" {
					xyLists[oldPath] = append(xyLists[oldPath], xy+":from")
				}
			}
		}
	}
	raws := make([]string, 0, len(xyLists))
	xyByRaw := make(map[string]string, len(xyLists))
	for p, codes := range xyLists {
		raws = append(raws, p)
		slices.Sort(codes)
		xyByRaw[p] = strings.Join(codes, ",")
	}
	slices.Sort(raws)
	return raws, xyByRaw
}

func parseRawDiffZ(data []byte) map[string]string {
	parts := bytes.Split(data, []byte{0})
	lists := make(map[string][]string)
	for i := 0; i < len(parts); i++ {
		meta := string(parts[i])
		if meta == "" || meta[0] != ':' {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) == 0 {
			continue
		}
		status := fields[len(fields)-1]
		if !strings.HasPrefix(meta, "::") && len(status) > 0 && (status[0] == 'R' || status[0] == 'C') {
			if i+2 >= len(parts) {
				break
			}
			oldPath := string(parts[i+1])
			newPath := string(parts[i+2])
			i += 2
			if oldPath != "" {
				lists[oldPath] = append(lists[oldPath], meta+"\x1ffrom:"+newPath)
			}
			if newPath != "" {
				lists[newPath] = append(lists[newPath], meta+"\x1fto:"+oldPath)
			}
			continue
		}
		if i+1 >= len(parts) {
			break
		}
		i++
		if p := string(parts[i]); p != "" {
			lists[p] = append(lists[p], meta)
		}
	}
	out := make(map[string]string, len(lists))
	for p, recs := range lists {
		slices.Sort(recs)
		out[p] = strings.Join(recs, "\x1e")
	}
	return out
}

func fingerprintWorkingTree(root *os.Root, rawPath string, remainingBudget *int64) (string, bool, string) {
	if root == nil {
		return "wt:unreadable", false, ""
	}
	rel := filepath.FromSlash(strings.TrimRight(rawPath, "/"))
	if rel == "" {
		return "wt:error:empty", false, "workspace path invalid"
	}
	fi, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "wt:missing", false, ""
		}
		return "wt:error:" + sha256Hex([]byte(err.Error())), false, "workspace path lstat failed"
	}
	mode := fi.Mode()
	if mode&os.ModeSymlink != 0 {
		target, rerr := root.Readlink(rel)
		if rerr != nil {
			return "wt:symlink-error:" + sha256Hex([]byte(rerr.Error())), false, "workspace symlink readlink failed"
		}
		return "wt:symlink:" + sha256Hex([]byte(target)), false, ""
	}
	if fi.IsDir() {
		return "wt:dir:" + strconv.FormatUint(uint64(mode.Perm()), 8), false, ""
	}
	if !mode.IsRegular() {
		return "wt:special:" + mode.String(), false, ""
	}

	size := fi.Size()
	perm := strconv.FormatUint(uint64(mode.Perm()), 8)
	sizeStr := strconv.FormatInt(size, 10)
	overBudget := size < 0 || size > maxFingerprintFileBytes || size > *remainingBudget

	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "wt:missing", false, ""
		}
		return "wt:error:" + sha256Hex([]byte(err.Error())), false, "workspace file open failed"
	}
	defer func() { _ = f.Close() }() // read-only

	// Re-verify opened handle is still a regular file after Lstat.
	openFI, err := f.Stat()
	if err != nil {
		return "wt:error:" + sha256Hex([]byte(err.Error())), false, "workspace file stat failed"
	}
	if !openFI.Mode().IsRegular() {
		return "wt:special:" + openFI.Mode().String(), false, ""
	}
	if openSize := openFI.Size(); openSize != size {
		size = openSize
		sizeStr = strconv.FormatInt(size, 10)
		overBudget = size < 0 || size > maxFingerprintFileBytes || size > *remainingBudget
	}

	h := sha256.New()
	if overBudget {
		var n int64
		if *remainingBudget > 0 {
			sample := min(maxFingerprintSampleSize, *remainingBudget)
			var cerr error
			n, cerr = io.CopyN(h, f, sample)
			if cerr != nil && !errors.Is(cerr, io.EOF) {
				return "wt:error:" + sha256Hex([]byte(cerr.Error())), true, "workspace file read failed"
			}
			*remainingBudget -= n
		}
		return fmt.Sprintf("wt:file-partial:%s:%s:%d:%d:%s",
			perm, sizeStr, openFI.ModTime().UnixNano(), n, hex.EncodeToString(h.Sum(nil))), true, ""
	}

	limit := min(maxFingerprintFileBytes, *remainingBudget)
	n, cerr := io.CopyN(h, f, limit+1)
	if cerr != nil && !errors.Is(cerr, io.EOF) {
		return "wt:error:" + sha256Hex([]byte(cerr.Error())), false, "workspace file read failed"
	}
	if n > limit {
		*remainingBudget = 0
		return fmt.Sprintf("wt:file-partial:%s:%s:%d:%d:%s",
			perm, sizeStr, openFI.ModTime().UnixNano(), n, hex.EncodeToString(h.Sum(nil))), true, ""
	}
	*remainingBudget -= n
	return fmt.Sprintf("wt:file:%s:%s:%d:%s", perm, sizeStr, n, hex.EncodeToString(h.Sum(nil))), false, ""
}

func unionSortedKeys(base []string, maps ...map[string]string) []string {
	total := len(base)
	for _, m := range maps {
		total += len(m)
	}
	if total == 0 {
		return nil
	}
	seen := make(map[string]struct{}, total)
	for _, p := range base {
		seen[p] = struct{}{}
	}
	for _, m := range maps {
		for p := range m {
			seen[p] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func appendObsErr(existing, add string) string {
	if add == "" {
		return existing
	}
	if existing == "" {
		return add
	}
	return existing + "; " + add
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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
