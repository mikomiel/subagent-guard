package scout

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/subagent-guard/internal/config"
)

func setupFixture(t *testing.T) (workDir, outsideSecret string) {
	t.Helper()
	outer := t.TempDir()
	workDir = filepath.Join(outer, "work")
	outsideSecret = filepath.Join(outer, "secret.txt")
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "sub", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "sub", ".git", "config"), []byte("nested-secret-git-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, ".GIT"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".GIT", "config"), []byte("upper-secret-git-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, ".github", "workflows"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".github", "workflows", "ci.yml"), []byte("name: CI\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".gitignore"), []byte("*.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideSecret, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".git", "config"), []byte("secret-git-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("line one\nalpha match\nline three\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "sub", "note.md"), []byte("beta alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "bin.dat"), []byte{0x00, 0x01, 0x02, 'a'}, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outsideSecret, filepath.Join(workDir, "escape.txt"))
	_ = os.Symlink(workDir, filepath.Join(workDir, "loop"))
	_ = os.Symlink(filepath.Join(workDir, ".git", "config"), filepath.Join(workDir, "leak"))
	_ = os.Symlink(filepath.Join(workDir, ".git"), filepath.Join(workDir, "gitlink"))
	return workDir, outsideSecret
}

func TestToolboxConfinementAndTools(t *testing.T) {
	t.Parallel()

	workDir, _ := setupFixture(t)
	tb, err := NewToolbox(workDir, []string{"read", "grep", "find", "ls"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tb.Close() }()

	// read
	out, err := tb.Execute(t.Context(), "read", []byte(`{"path":"hello.txt","start_line":2,"end_line":3}`))
	if err != nil || !strings.Contains(out, "2: alpha match") || strings.Contains(out, "1: line one") {
		t.Fatalf("read = %q err=%v", out, err)
	}
	// binary refused
	if _, err := tb.Execute(t.Context(), "read", []byte(`{"path":"bin.dat"}`)); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("expected binary refusal, got %v", err)
	}
	// traversal, outside symlink, nested/case-variant .git, and in-workspace .git symlinks refused across all tools
	for _, bad := range []string{
		`{"path":"../secret.txt"}`,
		`{"path":"/etc/passwd"}`,
		`{"path":".git/HEAD"}`,
		`{"path":"sub/.git"}`,
		`{"path":"sub/.git/config"}`,
		`{"path":".GIT/config"}`,
		`{"path":"sub/.GiT/config"}`,
		`{"path":".git./config"}`,
		`{"path":"escape.txt"}`,
		`{"path":"leak"}`,
		`{"path":"gitlink/config"}`,
	} {
		if _, err := tb.Execute(t.Context(), "read", []byte(bad)); err == nil {
			t.Fatalf("read %s unexpectedly succeeded", bad)
		}
	}
	for _, bad := range []string{`{"path":"sub/.git"}`, `{"path":"sub/.git/config"}`, `{"path":".GIT/config"}`, `{"path":"sub/.GiT/config"}`, `{"path":".git./config"}`} {
		if _, err := tb.Execute(t.Context(), "ls", []byte(bad)); err == nil || !strings.Contains(err.Error(), ".git") {
			t.Fatalf("ls %s expected .git refusal, got %v", bad, err)
		}
		if _, err := tb.Execute(t.Context(), "find", []byte(bad)); err == nil || !strings.Contains(err.Error(), ".git") {
			t.Fatalf("find %s expected .git refusal, got %v", bad, err)
		}
		grepArg := `{"pattern":"nested-secret","path":` + bad[len(`{"path":`):]
		if _, err := tb.Execute(t.Context(), "grep", []byte(grepArg)); err == nil || !strings.Contains(err.Error(), ".git") {
			t.Fatalf("grep %s expected .git refusal, got %v", grepArg, err)
		}
	}
	if rootLS, err := tb.Execute(t.Context(), "ls", []byte(`{"path":"."}`)); err != nil || strings.Contains(rootLS, ".GIT") || !strings.Contains(rootLS, ".gitignore") || !strings.Contains(rootLS, ".github") {
		t.Fatalf("ls . unexpected filtering: out=%q err=%v", rootLS, err)
	}
	if rootFind, err := tb.Execute(t.Context(), "find", []byte(`{"path":"."}`)); err != nil || strings.Contains(rootFind, ".GIT") || !strings.Contains(rootFind, ".gitignore") || !strings.Contains(rootFind, ".github/workflows/ci.yml") {
		t.Fatalf("find . unexpected filtering: out=%q err=%v", rootFind, err)
	}
	if giOut, err := tb.Execute(t.Context(), "read", []byte(`{"path":".gitignore"}`)); err != nil || !strings.Contains(giOut, "*.log") {
		t.Fatalf("read .gitignore failed: out=%q err=%v", giOut, err)
	}
	if ciOut, err := tb.Execute(t.Context(), "read", []byte(`{"path":".github/workflows/ci.yml"}`)); err != nil || !strings.Contains(ciOut, "name: CI") {
		t.Fatalf("read .github/workflows/ci.yml failed: out=%q err=%v", ciOut, err)
	}
	if upperOut, err := tb.Execute(t.Context(), "grep", []byte(`{"pattern":"upper-secret-git-config"}`)); err != nil || strings.Contains(upperOut, "upper-secret-git-config") {
		t.Fatalf("grep leaked .GIT content: out=%q err=%v", upperOut, err)
	}
	if subLS, err := tb.Execute(t.Context(), "ls", []byte(`{"path":"sub"}`)); err != nil || strings.Contains(subLS, ".git") {
		t.Fatalf("ls sub leaked nested .git: out=%q err=%v", subLS, err)
	}
	if nestedFind, err := tb.Execute(t.Context(), "find", []byte(`{"path":"sub"}`)); err != nil || strings.Contains(nestedFind, ".git") {
		t.Fatalf("find sub leaked nested .git: out=%q err=%v", nestedFind, err)
	}
	for _, bad := range []string{`{"path":"leak"}`, `{"path":"gitlink"}`, `{"path":"gitlink/config"}`} {
		if _, err := tb.Execute(t.Context(), "ls", []byte(bad)); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("ls %s expected symlink refusal, got %v", bad, err)
		}
		if _, err := tb.Execute(t.Context(), "find", []byte(bad)); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("find %s expected symlink refusal, got %v", bad, err)
		}
		grepArg := `{"pattern":"secret","path":` + bad[len(`{"path":`):]
		if _, err := tb.Execute(t.Context(), "grep", []byte(grepArg)); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("grep %s expected symlink refusal, got %v", grepArg, err)
		}
	}
	if secretOut, err := tb.Execute(t.Context(), "grep", []byte(`{"pattern":"secret-git-config"}`)); err != nil || strings.Contains(secretOut, "secret-git-config") {
		t.Fatalf("grep leaked .git content: out=%q err=%v", secretOut, err)
	}

	// grep skips binary, .git, and symlink cycles
	gout, err := tb.Execute(t.Context(), "grep", []byte(`{"pattern":"alpha","glob":"*.txt"}`))
	if err != nil || !strings.Contains(gout, "hello.txt:2: alpha match") || strings.Contains(gout, "note.md") {
		t.Fatalf("grep = %q err=%v", gout, err)
	}
	// find skips .git and symlink cycles
	fout, err := tb.Execute(t.Context(), "find", []byte(`{"pattern":"*.md"}`))
	if err != nil || strings.TrimSpace(fout) != "sub/note.md" {
		t.Fatalf("find = %q err=%v", fout, err)
	}
	// ls hides .git and .GIT while keeping .gitignore and .github
	lout, err := tb.Execute(t.Context(), "ls", []byte(`{"path":"."}`))
	if err != nil || !strings.Contains(lout, "hello.txt") || strings.Contains(lout, "\t.git\n") || strings.Contains(lout, "\t.GIT\n") {
		t.Fatalf("ls = %q err=%v", lout, err)
	}

	// Tool allowlist restricts both schemas and execution.
	narrow, err := NewToolbox(workDir, []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = narrow.Close() }()
	if len(narrow.Specs()) != 1 || narrow.Specs()[0].Name != "read" {
		t.Fatalf("unexpected narrow specs: %+v", narrow.Specs())
	}
	if _, err := narrow.Execute(t.Context(), "grep", []byte(`{"pattern":"alpha"}`)); err == nil {
		t.Fatal("narrow toolbox unexpectedly allowed grep")
	}
}

func TestScoutOpenAIMultiTurnAndSessionContinue(t *testing.T) {
	t.Parallel()

	workDir, _ := setupFixture(t)
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-oa-key" {
			t.Errorf("unexpected openai request: path=%s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode req: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch step.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"hello.txt\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":2}}}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"found alpha in hello.txt"}}],"usage":{"prompt_tokens":20,"completion_tokens":8,"total_tokens":28}}`))
		default:
			msgs := body["messages"].([]any)
			if len(msgs) < 5 {
				t.Errorf("expected resumed session history >=5 msgs, got %d", len(msgs))
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"follow-up done"}}],"usage":{"prompt_tokens":5,"completion_tokens":4,"total_tokens":9}}`))
		}
	}))
	defer srv.Close()

	role := config.RoleConfig{
		Backend:   "scout",
		APIFamily: "openai",
		Model:     "example-scout",
		BaseURL:   srv.URL + "/v1",
		Readonly:  true,
		Tools:     []string{"read"},
		MaxTurns:  4,
	}
	sess := filepath.Join(t.TempDir(), "session.jsonl")
	var events bytes.Buffer
	if err := Run(t.Context(), Request{
		Role:        role,
		Workdir:     workDir,
		Prompt:      "read hello.txt",
		SessionPath: sess,
		APIKey:      "test-oa-key",
		EventWriter: &events,
	}); err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	if !strings.Contains(events.String(), `"toolName":"read"`) || !strings.Contains(events.String(), "found alpha in hello.txt") {
		t.Fatalf("unexpected events: %s", events.String())
	}

	// Continue from saved session.jsonl.
	events.Reset()
	if err := Run(t.Context(), Request{
		Role:        role,
		Workdir:     workDir,
		Prompt:      "follow up",
		SessionPath: sess,
		APIKey:      "test-oa-key",
		EventWriter: &events,
	}); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if !strings.Contains(events.String(), "follow-up done") {
		t.Fatalf("unexpected resumed events: %s", events.String())
	}
}

func TestScoutAnthropicToolLoopRedirectRefusalAndMaxTurns(t *testing.T) {
	t.Parallel()

	workDir, _ := setupFixture(t)
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "test-an-key" || r.Header.Get("anthropic-version") != anthropicVersion {
			t.Errorf("unexpected anthropic request: path=%s", r.URL.Path)
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if step.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"content":[{"type":"tool_use","id":"tu1","name":"ls","input":{"path":"."}}],"usage":{"input_tokens":12,"output_tokens":6,"cache_read_input_tokens":3,"cache_creation_input_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"anthropic ok"}],"usage":{"input_tokens":8,"output_tokens":4}}`))
	}))
	defer srv.Close()

	role := config.RoleConfig{
		Backend:   "scout",
		APIFamily: "anthropic",
		Model:     "example-claude",
		BaseURL:   srv.URL,
		Readonly:  true,
		Tools:     []string{"ls"},
		MaxTurns:  4,
	}
	var events bytes.Buffer
	if err := Run(t.Context(), Request{
		Role:        role,
		Workdir:     workDir,
		Prompt:      "list files",
		APIKey:      "test-an-key",
		EventWriter: &events,
	}); err != nil {
		t.Fatalf("anthropic Run() error = %v", err)
	}
	if !strings.Contains(events.String(), `"toolName":"ls"`) || !strings.Contains(events.String(), "anthropic ok") {
		t.Fatalf("unexpected anthropic events: %s", events.String())
	}

	// Redirect refusal: target must never be hit and Authorization must not leak.
	var targetHit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()
	err := Run(t.Context(), Request{
		Role: config.RoleConfig{
			Backend: "scout", APIFamily: "openai", Model: "m", BaseURL: redir.URL, Readonly: true, Tools: []string{"ls"}, MaxTurns: 2,
		},
		Workdir: workDir,
		Prompt:  "test",
		APIKey:  "do-not-leak",
	})
	if err == nil || !strings.Contains(err.Error(), "redirect refused") || targetHit.Load() {
		t.Fatalf("redirect not refused cleanly: err=%v targetHit=%t", err, targetHit.Load())
	}

	// MaxTurns cap returns ErrMaxTurnsExceeded.
	loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c","type":"function","function":{"name":"ls","arguments":"{}"}}]}}]}`))
	}))
	defer loopSrv.Close()
	err = Run(t.Context(), Request{
		Role: config.RoleConfig{
			Backend: "scout", APIFamily: "openai", Model: "m", BaseURL: loopSrv.URL, Readonly: true, Tools: []string{"ls"}, MaxTurns: 2,
		},
		Workdir: workDir,
		Prompt:  "loop",
	})
	if !errors.Is(err, ErrMaxTurnsExceeded) {
		t.Fatalf("expected ErrMaxTurnsExceeded, got %v", err)
	}

	// Cancelled context fails promptly.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Run(ctx, Request{
		Role:    role,
		Workdir: workDir,
		Prompt:  "cancelled",
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestScoutErrorRedactsAPIKeyAcrossTruncationBoundary(t *testing.T) {
	t.Parallel()

	workDir, _ := setupFixture(t)
	apiKey := "boundary-test-token-0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("x", 245) + apiKey + " trailing"))
	}))
	defer srv.Close()

	err := Run(t.Context(), Request{
		Role: config.RoleConfig{
			Backend: "scout", APIFamily: "openai", Model: "m", BaseURL: srv.URL, Readonly: true, Tools: []string{"ls"}, MaxTurns: 2,
		},
		Workdir: workDir,
		Prompt:  "trigger error",
		APIKey:  apiKey,
	})
	if err == nil {
		t.Fatal("expected upstream HTTP 500 error")
	}
	if strings.Contains(err.Error(), "boundary-test") || strings.Contains(err.Error(), apiKey) {
		t.Fatalf("error leaked API key prefix across truncation boundary: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected [redacted] marker in error, got %v", err)
	}
}

func TestScoutPersistsSessionOnTurnError(t *testing.T) {
	t.Parallel()

	workDir, _ := setupFixture(t)
	var step atomic.Int32
	var resumedHasHistory atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode req: %v", err)
		}
		switch step.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"hello.txt\"}"}}]}}]}`))
		case 2:
			http.Error(w, "temporary upstream failure", http.StatusInternalServerError)
		default:
			raw, _ := jsonv2.Marshal(body["messages"])
			if strings.Contains(string(raw), "alpha match") && strings.Contains(string(raw), "resume after error") {
				resumedHasHistory.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"resumed ok"}}]}`))
		}
	}))
	defer srv.Close()

	role := config.RoleConfig{
		Backend:   "scout",
		APIFamily: "openai",
		Model:     "example-scout",
		BaseURL:   srv.URL + "/v1",
		Readonly:  true,
		Tools:     []string{"read"},
		MaxTurns:  4,
	}
	sess := filepath.Join(t.TempDir(), "session.jsonl")
	err := Run(t.Context(), Request{
		Role:        role,
		Workdir:     workDir,
		Prompt:      "first attempt",
		SessionPath: sess,
	})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
	info, serr := os.Stat(sess)
	if serr != nil {
		t.Fatalf("expected persisted session.jsonl after turn-2 error: %v", serr)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("session.jsonl mode = %o, want 0600", info.Mode().Perm())
	}
	rawSess, rerr := os.ReadFile(sess)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(rawSess), "alpha match") {
		t.Fatalf("persisted session missing turn-1 tool output: %s", string(rawSess))
	}

	var events bytes.Buffer
	if err := Run(t.Context(), Request{
		Role:        role,
		Workdir:     workDir,
		Prompt:      "resume after error",
		SessionPath: sess,
		EventWriter: &events,
	}); err != nil {
		t.Fatalf("resumed Run() error = %v", err)
	}
	if !resumedHasHistory.Load() || !strings.Contains(events.String(), "resumed ok") {
		t.Fatalf("resumed Run() did not transmit persisted turn-1 transcript: events=%s", events.String())
	}
}

type cancelAfterNReader struct {
	reads  int
	max    int
	cancel context.CancelFunc
	chunk  []byte
}

func (r *cancelAfterNReader) Read(p []byte) (int, error) {
	if r.reads >= r.max {
		return 0, io.EOF
	}
	r.reads++
	if r.reads == 2 && r.cancel != nil {
		r.cancel()
	}
	n := copy(p, r.chunk)
	return n, nil
}

func TestScoutToolBounds(t *testing.T) {
	t.Parallel()

	t.Run("execFind_early_stop", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workDir, "a"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"a/b.txt", "a/c.txt", "a-z.txt"} {
			if err := os.WriteFile(filepath.Join(workDir, rel), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		tb, err := NewToolbox(workDir, []string{"find"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tb.Close() }()

		// WalkDir visits a/, a/b.txt, a/c.txt before a-z.txt; stopping at max_results+1
		// prevents visiting a-z.txt (which sorts before a/ in global ASCII order).
		out, err := tb.Execute(t.Context(), "find", []byte(`{"path":".","max_results":2}`))
		if err != nil {
			t.Fatalf("find error: %v", err)
		}
		want := "a/\na/b.txt\n[results truncated]\n"
		if out != want {
			t.Fatalf("execFind walked past max_results+1:\n got: %q\nwant: %q", out, want)
		}

		// Exact fit (4 entries) must not report truncation and stays sorted.
		exact, err := tb.Execute(t.Context(), "find", []byte(`{"path":".","max_results":4}`))
		if err != nil {
			t.Fatalf("find exact error: %v", err)
		}
		wantExact := "a-z.txt\na/\na/b.txt\na/c.txt\n"
		if exact != wantExact {
			t.Fatalf("execFind exact fit mismatch:\n got: %q\nwant: %q", exact, wantExact)
		}
	})

	t.Run("readBoundedLine_cancels_long_line", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		src := &cancelAfterNReader{max: 20, cancel: cancel, chunk: bytes.Repeat([]byte("a"), 128)}
		_, trunc, rerr := readBoundedLine(ctx, bufio.NewReaderSize(src, 64), 16)
		if !errors.Is(rerr, context.Canceled) {
			t.Fatalf("readBoundedLine err = %v, want context.Canceled", rerr)
		}
		if !trunc {
			t.Fatal("expected trunc=true for line longer than limit")
		}
		if src.reads != 2 {
			t.Fatalf("readBoundedLine reads = %d, want 2 (stopped promptly on cancel)", src.reads)
		}
	})
}
