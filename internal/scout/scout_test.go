package scout

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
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
	if err := os.MkdirAll(filepath.Join(workDir, "sub"), 0o700); err != nil {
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
	// traversal, outside symlink, and in-workspace .git symlinks refused across all tools
	for _, bad := range []string{`{"path":"../secret.txt"}`, `{"path":"/etc/passwd"}`, `{"path":".git/HEAD"}`, `{"path":"escape.txt"}`, `{"path":"leak"}`, `{"path":"gitlink/config"}`} {
		if _, err := tb.Execute(t.Context(), "read", []byte(bad)); err == nil {
			t.Fatalf("read %s unexpectedly succeeded", bad)
		}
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
		t.Fatalf("grep leaked .git symlink content: out=%q err=%v", secretOut, err)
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
	// ls hides .git
	lout, err := tb.Execute(t.Context(), "ls", []byte(`{"path":"."}`))
	if err != nil || !strings.Contains(lout, "hello.txt") || strings.Contains(lout, ".git") {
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
