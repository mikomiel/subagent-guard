// Package scout implements a pure-Go, zero-dependency, read-only LLM scout
// backend confined to a workspace via os.Root.
package scout

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxToolOutputBytes  = 32 << 10
	maxGrepFileBytes    = 2 << 20
	maxGrepPatternBytes = 512
	maxGrepSnippetBytes = 300
	maxBinaryProbeBytes = 8192
	defaultReadLines    = 200
	maxReadLines        = 500
	maxReadLineBytes    = 64 << 10
	defaultGrepResults  = 50
	maxGrepResults      = 100
	defaultFindResults  = 100
	maxFindResults      = 200
	defaultLSEntries    = 100
	maxLSEntries        = 200
)

// ToolSpec describes one read-only tool schema exposed to the LLM.
type ToolSpec struct {
	Name        string
	Description string
	Schema      map[string]any
}

// Toolbox exposes allowlisted read-only tools confined via os.Root.
type Toolbox struct {
	root    *os.Root
	allowed map[string]bool
	specs   []ToolSpec
}

// NewToolbox opens workdir with os.Root and enables only tools listed in allowedTools.
func NewToolbox(workdir string, allowedTools []string) (*Toolbox, error) {
	if strings.TrimSpace(workdir) == "" {
		return nil, errors.New("workdir is required")
	}
	root, err := os.OpenRoot(workdir)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}

	allowed := make(map[string]bool, len(allowedTools))
	for _, name := range allowedTools {
		allowed[name] = true
	}

	allSpecs := []ToolSpec{
		{
			Name:        "read",
			Description: "Read a bounded UTF-8 text line range from a file inside the workspace.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "Workspace-relative file path."},
					"start_line": map[string]any{"type": "integer", "minimum": 1, "description": "1-based start line (default 1)."},
					"end_line":   map[string]any{"type": "integer", "minimum": 1, "description": "1-based end line (default start_line+199, max 500 lines)."},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "grep",
			Description: "Search text files inside the workspace using a Go RE2 regular expression.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern":     map[string]any{"type": "string", "description": "Go RE2 regex pattern (max 512 bytes)."},
					"path":        map[string]any{"type": "string", "description": "Workspace-relative directory or file (default '.')."},
					"glob":        map[string]any{"type": "string", "description": "Optional basename glob filter."},
					"max_results": map[string]any{"type": "integer", "minimum": 1, "maximum": maxGrepResults, "description": "Maximum matches (default 50)."},
				},
				"required":             []string{"pattern"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "find",
			Description: "List files and directories under a workspace path matching an optional glob or substring.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Workspace-relative directory (default '.')."},
					"pattern":     map[string]any{"type": "string", "description": "Optional glob or case-insensitive substring."},
					"max_results": map[string]any{"type": "integer", "minimum": 1, "maximum": maxFindResults, "description": "Maximum entries (default 100)."},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "ls",
			Description: "List direct entries of a directory inside the workspace.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Workspace-relative directory (default '.')."},
					"max_entries": map[string]any{"type": "integer", "minimum": 1, "maximum": maxLSEntries, "description": "Maximum entries (default 100)."},
				},
				"additionalProperties": false,
			},
		},
	}

	specs := make([]ToolSpec, 0, len(allSpecs))
	for _, spec := range allSpecs {
		if allowed[spec.Name] {
			specs = append(specs, spec)
		}
	}
	return &Toolbox{root: root, allowed: allowed, specs: specs}, nil
}

// Close closes the underlying os.Root handle.
func (t *Toolbox) Close() error {
	if t == nil || t.root == nil {
		return nil
	}
	return t.root.Close()
}

// Specs returns the allowlisted tool definitions advertised to the model.
func (t *Toolbox) Specs() []ToolSpec {
	return slices.Clone(t.specs)
}

// Execute runs one allowlisted tool inside the os.Root workspace.
func (t *Toolbox) Execute(ctx context.Context, name string, rawArgs []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.allowed[name] {
		return "", fmt.Errorf("tool %q is not allowed for this role", name)
	}
	rawArgs = bytes.TrimSpace(rawArgs)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		rawArgs = []byte("{}")
	}

	switch name {
	case "read":
		return t.execRead(ctx, rawArgs)
	case "grep":
		return t.execGrep(ctx, rawArgs)
	case "find":
		return t.execFind(ctx, rawArgs)
	case "ls":
		return t.execLS(rawArgs)
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func (t *Toolbox) execRead(ctx context.Context, raw []byte) (string, error) {
	var args struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
		return "", fmt.Errorf("invalid read arguments: %w", err)
	}
	rel, err := cleanRelPath(args.Path, false)
	if err != nil {
		return "", err
	}
	if err := t.rejectSymlinkComponents(rel); err != nil {
		return "", err
	}
	startLine := args.StartLine
	if startLine == 0 {
		startLine = 1
	}
	if startLine < 1 {
		return "", errors.New("start_line must be >= 1")
	}
	endLine := args.EndLine
	if endLine == 0 {
		endLine = startLine + defaultReadLines - 1
	}
	if endLine < startLine {
		return "", errors.New("end_line must be >= start_line")
	}
	if endLine-startLine+1 > maxReadLines {
		endLine = startLine + maxReadLines - 1
	}

	info, err := t.root.Stat(rel)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", rel, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory", rel)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", rel)
	}

	f, err := t.root.Open(rel)
	if err != nil {
		return "", fmt.Errorf("open %q: %w", rel, err)
	}
	defer func() { _ = f.Close() }()

	probe, err := readProbe(f)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", rel, err)
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return "", fmt.Errorf("%q appears to be a binary file", rel)
	}

	reader := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(probe), f), 8192)
	var out strings.Builder
	truncated := false
	for lineNo := 1; lineNo <= endLine; lineNo++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		line, lineTrunc, readErr := readBoundedLine(ctx, reader, maxReadLineBytes)
		if len(line) > 0 && lineNo >= startLine {
			clean := sanitizeUTF8(strings.TrimSuffix(line, "\r"))
			if lineTrunc {
				clean += " [line truncated]"
			}
			entry := fmt.Sprintf("%d: %s\n", lineNo, clean)
			if out.Len()+len(entry) > maxToolOutputBytes {
				truncated = true
				break
			}
			out.WriteString(entry)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", fmt.Errorf("read %q: %w", rel, readErr)
		}
	}
	if truncated {
		out.WriteString("[output truncated]\n")
	}
	return capToolUTF8(out.String(), maxToolOutputBytes), nil
}

func (t *Toolbox) execGrep(ctx context.Context, raw []byte) (string, error) {
	var args struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		MaxResults int    `json:"max_results"`
	}
	if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
		return "", fmt.Errorf("invalid grep arguments: %w", err)
	}
	if args.Pattern == "" {
		return "", errors.New("pattern is required")
	}
	if len(args.Pattern) > maxGrepPatternBytes {
		return "", fmt.Errorf("pattern exceeds %d bytes", maxGrepPatternBytes)
	}
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex pattern: %w", err)
	}
	if args.Glob != "" {
		if _, merr := path.Match(args.Glob, "example.go"); merr != nil {
			return "", fmt.Errorf("invalid glob %q: %w", args.Glob, merr)
		}
	}
	rel, err := cleanRelPath(args.Path, true)
	if err != nil {
		return "", err
	}
	if err := t.rejectSymlinkComponents(rel); err != nil {
		return "", err
	}
	maxRes := args.MaxResults
	if maxRes == 0 {
		maxRes = defaultGrepResults
	}
	if maxRes < 1 || maxRes > maxGrepResults {
		return "", fmt.Errorf("max_results must be between 1 and %d", maxGrepResults)
	}

	var out strings.Builder
	matches := 0
	stoppedEarly := false
	errStop := errors.New("stop walk")

	walkErr := fs.WalkDir(t.root.FS(), rel, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if isGitComponent(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if isGitPath(p) {
			return nil
		}
		if args.Glob != "" {
			ok, _ := path.Match(args.Glob, path.Base(p))
			if !ok {
				return nil
			}
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > maxGrepFileBytes {
			return nil
		}

		f, oerr := t.root.Open(p)
		if oerr != nil {
			return nil
		}
		defer func() { _ = f.Close() }()

		probe, perr := readProbe(f)
		if perr != nil || bytes.IndexByte(probe, 0) >= 0 {
			return nil
		}
		reader := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(probe), f), 8192)
		for lineNo := 1; ; lineNo++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			line, _, rerr := readBoundedLine(ctx, reader, maxReadLineBytes)
			if len(line) > 0 {
				trimmed := strings.TrimSuffix(line, "\r")
				if re.MatchString(trimmed) {
					snippet := capToolUTF8(sanitizeUTF8(trimmed), maxGrepSnippetBytes)
					entry := fmt.Sprintf("%s:%d: %s\n", p, lineNo, snippet)
					if out.Len()+len(entry) > maxToolOutputBytes {
						stoppedEarly = true
						return errStop
					}
					out.WriteString(entry)
					matches++
					if matches >= maxRes {
						stoppedEarly = true
						return errStop
					}
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				break
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return "", walkErr
	}
	if matches == 0 {
		return "no matches\n", nil
	}
	if stoppedEarly && out.Len()+24 <= maxToolOutputBytes {
		out.WriteString("[results truncated]\n")
	}
	return capToolUTF8(out.String(), maxToolOutputBytes), nil
}

func (t *Toolbox) execFind(ctx context.Context, raw []byte) (string, error) {
	var args struct {
		Path       string `json:"path"`
		Pattern    string `json:"pattern"`
		MaxResults int    `json:"max_results"`
	}
	if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
		return "", fmt.Errorf("invalid find arguments: %w", err)
	}
	rel, err := cleanRelPath(args.Path, true)
	if err != nil {
		return "", err
	}
	if err := t.rejectSymlinkComponents(rel); err != nil {
		return "", err
	}
	maxRes := args.MaxResults
	if maxRes == 0 {
		maxRes = defaultFindResults
	}
	if maxRes < 1 || maxRes > maxFindResults {
		return "", fmt.Errorf("max_results must be between 1 and %d", maxFindResults)
	}
	hasGlobMeta := strings.ContainsAny(args.Pattern, "*?[")
	if hasGlobMeta {
		if _, merr := path.Match(args.Pattern, "example.go"); merr != nil {
			return "", fmt.Errorf("invalid pattern %q: %w", args.Pattern, merr)
		}
	}
	lowerSub := strings.ToLower(args.Pattern)

	entries := make([]string, 0)
	truncated := false
	errStop := errors.New("stop walk")
	walkErr := fs.WalkDir(t.root.FS(), rel, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() && isGitComponent(d.Name()) {
			return fs.SkipDir
		}
		if isGitPath(p) {
			return nil
		}
		if args.Pattern != "" {
			if hasGlobMeta {
				okBase, _ := path.Match(args.Pattern, d.Name())
				okFull, _ := path.Match(args.Pattern, p)
				if !okBase && !okFull {
					return nil
				}
			} else if !strings.Contains(strings.ToLower(p), lowerSub) {
				return nil
			}
		}
		if len(entries) >= maxRes {
			truncated = true
			return errStop
		}
		label := p
		if d.IsDir() {
			label += "/"
		}
		entries = append(entries, sanitizeUTF8(label))
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return "", walkErr
	}
	slices.Sort(entries)

	var out strings.Builder
	for _, entry := range entries {
		line := entry + "\n"
		if out.Len()+len(line) > maxToolOutputBytes {
			truncated = true
			break
		}
		out.WriteString(line)
	}
	if len(entries) == 0 {
		return "no entries\n", nil
	}
	if truncated && out.Len()+24 <= maxToolOutputBytes {
		out.WriteString("[results truncated]\n")
	}
	return capToolUTF8(out.String(), maxToolOutputBytes), nil
}

func (t *Toolbox) execLS(raw []byte) (string, error) {
	var args struct {
		Path       string `json:"path"`
		MaxEntries int    `json:"max_entries"`
	}
	if err := jsonv2.Unmarshal(raw, &args, jsonv2.RejectUnknownMembers(true)); err != nil {
		return "", fmt.Errorf("invalid ls arguments: %w", err)
	}
	rel, err := cleanRelPath(args.Path, true)
	if err != nil {
		return "", err
	}
	if err := t.rejectSymlinkComponents(rel); err != nil {
		return "", err
	}
	maxEnt := args.MaxEntries
	if maxEnt == 0 {
		maxEnt = defaultLSEntries
	}
	if maxEnt < 1 || maxEnt > maxLSEntries {
		return "", fmt.Errorf("max_entries must be between 1 and %d", maxLSEntries)
	}

	entries, err := fs.ReadDir(t.root.FS(), rel)
	if err != nil {
		return "", fmt.Errorf("readdir %q: %w", rel, err)
	}
	filtered := make([]fs.DirEntry, 0, len(entries))
	for _, e := range entries {
		if isGitComponent(e.Name()) {
			continue
		}
		filtered = append(filtered, e)
	}
	slices.SortFunc(filtered, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	var out strings.Builder
	truncated := false
	if len(filtered) > maxEnt {
		filtered = filtered[:maxEnt]
		truncated = true
	}
	for _, e := range filtered {
		kind := "file"
		size := int64(0)
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			kind = "symlink"
		case e.IsDir():
			kind = "dir"
		default:
			if info, ierr := e.Info(); ierr == nil {
				size = info.Size()
			}
		}
		line := fmt.Sprintf("%s\t%d\t%s\n", kind, size, sanitizeUTF8(e.Name()))
		if out.Len()+len(line) > maxToolOutputBytes {
			truncated = true
			break
		}
		out.WriteString(line)
	}
	if truncated && out.Len()+24 <= maxToolOutputBytes {
		out.WriteString("[entries truncated]\n")
	}
	return capToolUTF8(out.String(), maxToolOutputBytes), nil
}

func cleanRelPath(raw string, allowDot bool) (string, error) {
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("path must not contain NUL bytes")
	}
	if raw == "" {
		if allowDot {
			return ".", nil
		}
		return "", errors.New("path is required")
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
		return "", errors.New("path must be relative to workspace")
	}
	cleaned := path.Clean(strings.ReplaceAll(raw, "\\", "/"))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("path escapes workspace")
	}
	if isGitPath(cleaned) {
		return "", errors.New("access to .git metadata is forbidden")
	}
	if cleaned == "." && !allowDot {
		return "", errors.New("file path must not be '.'")
	}
	if !fs.ValidPath(cleaned) {
		return "", fmt.Errorf("invalid workspace path %q", raw)
	}
	return cleaned, nil
}

func (t *Toolbox) rejectSymlinkComponents(rel string) error {
	if rel == "." {
		return nil
	}
	cur := ""
	for part := range strings.SplitSeq(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = path.Join(cur, part)
		}
		info, err := t.root.Lstat(cur)
		if err != nil {
			return fmt.Errorf("stat %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not permitted: %q", cur)
		}
	}
	return nil
}

func isGitComponent(name string) bool {
	return strings.EqualFold(strings.TrimRight(name, ". "), ".git")
}

func isGitPath(p string) bool {
	for seg := range strings.SplitSeq(strings.ReplaceAll(p, "\\", "/"), "/") {
		if isGitComponent(seg) {
			return true
		}
	}
	return false
}

func readProbe(r io.Reader) ([]byte, error) {
	buf := make([]byte, maxBinaryProbeBytes)
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return buf[:n], nil
	}
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func readBoundedLine(ctx context.Context, r *bufio.Reader, limit int) (string, bool, error) {
	var buf []byte
	truncated := false
	for {
		if err := ctx.Err(); err != nil {
			return "", truncated, err
		}
		chunk, err := r.ReadSlice('\n')
		if len(chunk) > 0 {
			end := len(chunk)
			hasNL := chunk[end-1] == '\n'
			if hasNL {
				end--
			}
			if !truncated {
				rem := limit - len(buf)
				if rem <= 0 {
					truncated = true
				} else if end > rem {
					buf = append(buf, chunk[:rem]...)
					truncated = true
				} else {
					buf = append(buf, chunk[:end]...)
				}
			}
			if hasNL {
				return string(buf), truncated, nil
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return string(buf), truncated, err
	}
}

func sanitizeUTF8(s string) string {
	return strings.ToValidUTF8(s, "\uFFFD")
}

func capToolUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
