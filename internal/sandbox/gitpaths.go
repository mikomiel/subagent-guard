package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxGitPointerBytes = 64 << 10

// GitPaths describes the repository metadata paths that must stay read-only.
type GitPaths struct {
	DotGitPath   string
	DotGitIsFile bool
	GitDir       string
	CommonDir    string
}

// AllROPaths returns deduplicated linked-worktree Git directories (both inside and outside workdir).
func (g GitPaths) AllROPaths() []string {
	seen := make(map[string]struct{}, 2)
	out := make([]string, 0, 2)
	for _, p := range []string{g.GitDir, g.CommonDir} {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// ExternalROPaths returns deduplicated linked-worktree Git directories outside workdir.
func (g GitPaths) ExternalROPaths(workdir string) []string {
	out := make([]string, 0, 2)
	for _, p := range g.AllROPaths() {
		if isWithin(p, workdir) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func resolveGitPaths(canonWork string, forbidden []string, p *Planner) (GitPaths, error) {
	dotGit := filepath.Join(canonWork, ".git")
	info, err := p.lstat(dotGit)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return GitPaths{}, nil
		}
		return GitPaths{}, fmt.Errorf("%w: lstat %s: %v", ErrInvalidGitPointer, dotGit, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return GitPaths{}, fmt.Errorf("%w: %s must not be a symlink", ErrInvalidGitPointer, dotGit)
	}
	if info.IsDir() {
		return GitPaths{DotGitPath: dotGit, DotGitIsFile: false}, nil
	}
	if !info.Mode().IsRegular() {
		return GitPaths{}, fmt.Errorf("%w: %s is neither a directory nor a regular file", ErrInvalidGitPointer, dotGit)
	}

	raw, err := p.readBounded(dotGit, maxGitPointerBytes)
	if err != nil {
		return GitPaths{}, fmt.Errorf("%w: read %s: %v", ErrInvalidGitPointer, dotGit, err)
	}
	gitDirTarget, err := parseGitDirPointer(string(raw))
	if err != nil {
		return GitPaths{}, fmt.Errorf("%w: %s: %v", ErrInvalidGitPointer, dotGit, err)
	}
	if !filepath.IsAbs(gitDirTarget) {
		gitDirTarget = filepath.Join(canonWork, gitDirTarget)
	}
	resolvedGitDir, err := resolveExistingDir(gitDirTarget, p)
	if err != nil {
		return GitPaths{}, fmt.Errorf("%w: gitdir %q: %v", ErrInvalidGitPointer, gitDirTarget, err)
	}
	if err := validateGitTargetDir("gitdir", resolvedGitDir, canonWork, forbidden, p); err != nil {
		return GitPaths{}, err
	}
	if err := requireGitDirMarkers(resolvedGitDir, false, p); err != nil {
		return GitPaths{}, err
	}

	gp := GitPaths{
		DotGitPath:   dotGit,
		DotGitIsFile: true,
		GitDir:       resolvedGitDir,
	}

	commonFile := filepath.Join(resolvedGitDir, "commondir")
	cinfo, err := p.lstat(commonFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return gp, nil
		}
		return GitPaths{}, fmt.Errorf("%w: lstat %s: %v", ErrInvalidGitPointer, commonFile, err)
	}
	if cinfo.Mode()&os.ModeSymlink != 0 || !cinfo.Mode().IsRegular() {
		return GitPaths{}, fmt.Errorf("%w: %s must be a regular file", ErrInvalidGitPointer, commonFile)
	}
	craw, err := p.readBounded(commonFile, maxGitPointerBytes)
	if err != nil {
		return GitPaths{}, fmt.Errorf("%w: read %s: %v", ErrInvalidGitPointer, commonFile, err)
	}
	commonTarget := strings.TrimSpace(string(craw))
	if commonTarget == "" || strings.ContainsAny(commonTarget, "\x00\r\n") {
		return GitPaths{}, fmt.Errorf("%w: invalid commondir contents in %s", ErrInvalidGitPointer, commonFile)
	}
	if !filepath.IsAbs(commonTarget) {
		commonTarget = filepath.Join(resolvedGitDir, commonTarget)
	}
	resolvedCommon, err := resolveExistingDir(commonTarget, p)
	if err != nil {
		return GitPaths{}, fmt.Errorf("%w: commondir %q: %v", ErrInvalidGitPointer, commonTarget, err)
	}
	if err := validateGitTargetDir("commondir", resolvedCommon, canonWork, forbidden, p); err != nil {
		return GitPaths{}, err
	}
	if err := requireGitDirMarkers(resolvedCommon, true, p); err != nil {
		return GitPaths{}, err
	}
	gp.CommonDir = resolvedCommon
	return gp, nil
}

func validateGitTargetDir(label, target, canonWork string, forbidden []string, p *Planner) error {
	if err := p.checkSafeDirectory(target); err != nil {
		return fmt.Errorf("%w: %s %q: %v", ErrInvalidGitPointer, label, target, err)
	}
	for _, f := range forbidden {
		if f != "" && pathsOverlap(target, f) {
			return fmt.Errorf("%w: %s %q overlaps protected path %q", ErrInvalidGitPointer, label, target, f)
		}
	}
	if isWithin(canonWork, target) {
		return fmt.Errorf("%w: %s %q must not equal or contain workdir %q", ErrInvalidGitPointer, label, target, canonWork)
	}
	return nil
}

func requireGitDirMarkers(dir string, requireObjects bool, p *Planner) error {
	headPath := filepath.Join(dir, "HEAD")
	headInfo, err := p.lstat(headPath)
	if err != nil || !headInfo.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is missing regular HEAD file", ErrInvalidGitPointer, dir)
	}
	objInfo, objErr := p.lstat(filepath.Join(dir, "objects"))
	hasObjects := objErr == nil && objInfo.IsDir()
	if requireObjects {
		if !hasObjects {
			return fmt.Errorf("%w: commondir %s is missing objects directory", ErrInvalidGitPointer, dir)
		}
		return nil
	}
	commonInfo, commonErr := p.lstat(filepath.Join(dir, "commondir"))
	hasCommonFile := commonErr == nil && commonInfo.Mode().IsRegular()
	if !hasObjects && !hasCommonFile {
		return fmt.Errorf("%w: gitdir %s must contain objects directory or regular commondir file", ErrInvalidGitPointer, dir)
	}
	return nil
}

func parseGitDirPointer(content string) (string, error) {
	trimmed := strings.TrimSpace(content)
	if strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", errors.New("pointer must be a single line without NUL bytes")
	}
	rest, ok := strings.CutPrefix(trimmed, "gitdir:")
	if !ok {
		return "", errors.New("missing gitdir: prefix")
	}
	target := strings.TrimSpace(rest)
	if target == "" {
		return "", errors.New("empty gitdir target")
	}
	return target, nil
}

func resolveExistingDir(path string, p *Planner) (string, error) {
	info, err := p.stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("not a directory")
	}
	resolved, err := p.evalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func readFileBoundedDefault(path string, limit int64) (data []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	data, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}
