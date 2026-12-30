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
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestScoutOpenAIReasoningContentRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("preserves_across_tool_loop_and_continue", func(t *testing.T) {
		t.Parallel()
		workDir, _ := setupFixture(t)
		var step atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
				t.Errorf("decode req: %v", err)
			}
			msgs, _ := body["messages"].([]any)
			w.Header().Set("Content-Type", "application/json")
			switch step.Add(1) {
			case 1:
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"reasoning_content":"Need to inspect hello.txt first.","tool_calls":[{"id":"r1","type":"function","function":{"name":"read","arguments":"{\"path\":\"hello.txt\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
			case 2:
				found := false
				for _, raw := range msgs {
					m, _ := raw.(map[string]any)
					if m["role"] == "assistant" {
						found = true
						if m["reasoning_content"] != "Need to inspect hello.txt first." {
							t.Errorf("turn 2 assistant reasoning_content = %#v, want echoed reasoning", m["reasoning_content"])
						}
						if _, ok := m["tool_calls"]; !ok {
							t.Errorf("turn 2 assistant missing tool_calls: %#v", m)
						}
					}
				}
				if !found {
					t.Errorf("turn 2 missing assistant message: %#v", msgs)
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"alpha","reasoning_content":"Confirmed alpha."}}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`))
			default:
				var got []string
				for _, raw := range msgs {
					m, _ := raw.(map[string]any)
					if m["role"] == "assistant" {
						rc, _ := m["reasoning_content"].(string)
						got = append(got, rc)
					}
				}
				want := []string{"Need to inspect hello.txt first.", "Confirmed alpha."}
				if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
					t.Errorf("resumed assistant reasoning_content = %#v, want %#v", got, want)
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"continued ok","reasoning_content":null}}],"usage":{"prompt_tokens":8,"completion_tokens":4,"total_tokens":12}}`))
			}
		}))
		defer srv.Close()

		role := config.RoleConfig{
			Backend:   "scout",
			APIFamily: "openai",
			Model:     "example-thinking",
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
		if !strings.Contains(events.String(), "alpha") {
			t.Fatalf("events missing final reply alpha: %s", events.String())
		}
		if strings.Contains(events.String(), "Need to inspect hello.txt first.") || strings.Contains(events.String(), "Confirmed alpha.") {
			t.Fatalf("events must not leak reasoning_content: %s", events.String())
		}
		sessRaw, err := os.ReadFile(sess)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(sessRaw), `"reasoning_content":"Need to inspect hello.txt first."`) ||
			!strings.Contains(string(sessRaw), `"reasoning_content":"Confirmed alpha."`) {
			t.Fatalf("session.jsonl missing reasoning_content: %s", sessRaw)
		}

		events.Reset()
		if err := Run(t.Context(), Request{
			Role:        role,
			Workdir:     workDir,
			Prompt:      "follow up",
			SessionPath: sess,
			APIKey:      "test-oa-key",
			EventWriter: &events,
		}); err != nil {
			t.Fatalf("resumed Run() error = %v", err)
		}
		if !strings.Contains(events.String(), "continued ok") {
			t.Fatalf("resumed events missing reply: %s", events.String())
		}
	})

	t.Run("omits_empty_reasoning_content", func(t *testing.T) {
		t.Parallel()
		workDir, _ := setupFixture(t)
		var step atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
				t.Errorf("decode req: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			if step.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"r2","type":"function","function":{"name":"read","arguments":"{\"path\":\"hello.txt\"}"}}]}}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
				return
			}
			msgs, _ := body["messages"].([]any)
			for _, raw := range msgs {
				m, _ := raw.(map[string]any)
				if m["role"] == "assistant" {
					if _, present := m["reasoning_content"]; present {
						t.Errorf("non-thinking assistant message must omit reasoning_content key: %#v", m)
					}
				}
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
		}))
		defer srv.Close()

		role := config.RoleConfig{
			Backend:   "scout",
			APIFamily: "openai",
			Model:     "example-plain",
			BaseURL:   srv.URL + "/v1",
			Readonly:  true,
			Tools:     []string{"read"},
			MaxTurns:  4,
		}
		if err := Run(t.Context(), Request{
			Role:    role,
			Workdir: workDir,
			Prompt:  "read hello.txt",
			APIKey:  "test-oa-key",
		}); err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	})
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

type cancelOnEventWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	match   string
	nth     int
	seen    int
	cancel  context.CancelFunc
	onMatch func()
}

func (w *cancelOnEventWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if w.match != "" && strings.Contains(string(p), w.match) {
		w.seen++
		if w.seen == w.nth {
			if w.onMatch != nil {
				w.onMatch()
			}
			w.cancel()
		}
	}
	return len(p), nil
}

func validateOpenAIMessages(rawMsgs []any) error {
	pending := make(map[string]bool)
	for i, item := range rawMsgs {
		m, ok := item.(map[string]any)
		if !ok {
			return errors.New("message is not an object")
		}
		role, _ := m["role"].(string)
		if role == "tool" {
			id, _ := m["tool_call_id"].(string)
			if id == "" || !pending[id] {
				return errors.New("unexpected or orphaned tool message at index " + string(rune('0'+i%10)))
			}
			delete(pending, id)
			continue
		}
		if len(pending) > 0 {
			return errors.New("unanswered tool_calls before role " + role)
		}
		if role == "assistant" {
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, tcItem := range tcs {
					tc, _ := tcItem.(map[string]any)
					id, _ := tc["id"].(string)
					if id == "" || pending[id] {
						return errors.New("invalid or duplicate tool_call id")
					}
					pending[id] = true
				}
			}
		}
	}
	if len(pending) > 0 {
		return errors.New("unanswered trailing tool_calls")
	}
	return nil
}

func validateAnthropicMessages(rawMsgs []any) error {
	if len(rawMsgs) == 0 {
		return errors.New("messages must be non-empty")
	}
	prevRole := ""
	pending := make(map[string]bool)
	for _, item := range rawMsgs {
		m, ok := item.(map[string]any)
		if !ok {
			return errors.New("message is not an object")
		}
		role, _ := m["role"].(string)
		if role != "user" && role != "assistant" {
			return errors.New("invalid role " + role)
		}
		if prevRole == role {
			return errors.New("roles must alternate: consecutive " + role)
		}
		content, ok := m["content"].([]any)
		if !ok || len(content) == 0 {
			return errors.New("content must be non-empty array")
		}
		if len(pending) > 0 {
			if role != "user" {
				return errors.New("unanswered tool_use before role " + role)
			}
			sawNonToolResult := false
			for _, blkItem := range content {
				blk, _ := blkItem.(map[string]any)
				btype, _ := blk["type"].(string)
				if btype == "tool_result" {
					if sawNonToolResult {
						return errors.New("tool_result must precede non-tool_result blocks")
					}
					id, _ := blk["tool_use_id"].(string)
					if id == "" || !pending[id] {
						return errors.New("unexpected or duplicate tool_result id")
					}
					delete(pending, id)
				} else {
					sawNonToolResult = true
				}
			}
			if len(pending) > 0 {
				return errors.New("unanswered tool_use ids in following user message")
			}
		} else {
			for _, blkItem := range content {
				blk, _ := blkItem.(map[string]any)
				if btype, _ := blk["type"].(string); btype == "tool_result" {
					return errors.New("unexpected tool_result without preceding tool_use")
				}
			}
		}
		if role == "assistant" {
			for _, blkItem := range content {
				blk, _ := blkItem.(map[string]any)
				if btype, _ := blk["type"].(string); btype == "tool_use" {
					id, _ := blk["id"].(string)
					if id == "" || pending[id] {
						return errors.New("invalid or duplicate tool_use id")
					}
					pending[id] = true
				}
			}
		}
		prevRole = role
	}
	if len(pending) > 0 {
		return errors.New("unanswered trailing tool_use")
	}
	return nil
}

func newStrictScoutServer(t *testing.T, family string, firstTurnBody string, onResume func(rawMsgs []any)) *httptest.Server {
	t.Helper()
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
			http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
			return
		}
		rawMsgs, _ := body["messages"].([]any)
		var verr error
		if family == "openai" {
			verr = validateOpenAIMessages(rawMsgs)
		} else {
			verr = validateAnthropicMessages(rawMsgs)
		}
		if verr != nil {
			http.Error(w, verr.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if step.Add(1) == 1 {
			_, _ = w.Write([]byte(firstTurnBody))
			return
		}
		if onResume != nil {
			onResume(rawMsgs)
		}
		if family == "openai" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"resumed ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":4,"total_tokens":9}}`))
		} else {
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"resumed ok"}],"usage":{"input_tokens":5,"output_tokens":4}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type manualErrCtx struct {
	context.Context
	mu   sync.Mutex
	err  error
	done chan struct{}
	once sync.Once
}

func newManualErrCtx(parent context.Context) (*manualErrCtx, func(error)) {
	c := &manualErrCtx{Context: parent, done: make(chan struct{})}
	return c, func(cause error) {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = cause
			c.mu.Unlock()
			close(c.done)
		})
	}
}

func (c *manualErrCtx) Done() <-chan struct{} {
	return c.done
}

func (c *manualErrCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return c.Context.Err()
}

func (c *manualErrCtx) Deadline() (time.Time, bool) {
	return c.Context.Deadline()
}

func readSessionJSONL(t *testing.T, path string) []Message {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read session.jsonl: %v", err)
	}
	var msgs []Message
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var m Message
		if err := jsonv2.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("decode session line %q: %v", line, err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func writeSessionJSONL(t *testing.T, path string, msgs []Message) {
	t.Helper()
	var buf bytes.Buffer
	for _, m := range msgs {
		data, err := jsonv2.Marshal(m)
		if err != nil {
			t.Fatalf("encode message: %v", err)
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write poisoned session.jsonl: %v", err)
	}
}

func TestScoutInterruptAndResumeStrictProviders(t *testing.T) {
	t.Parallel()

	families := []struct {
		name      string
		firstTurn string
	}{
		{
			name:      "openai",
			firstTurn: `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"hello.txt\"}"}},{"id":"c2","type":"function","function":{"name":"ls","arguments":"{\"path\":\".\"}"}},{"id":"c3","type":"function","function":{"name":"find","arguments":"{\"pattern\":\"*.md\"}"}}]}}]}`,
		},
		{
			name:      "anthropic",
			firstTurn: `{"content":[{"type":"tool_use","id":"c1","name":"read","input":{"path":"hello.txt"}},{"type":"tool_use","id":"c2","name":"ls","input":{"path":"."}},{"type":"tool_use","id":"c3","name":"find","input":{"pattern":"*.md"}}]}`,
		},
	}

	cases := []struct {
		name        string
		match       string
		nth         int
		cause       error
		wantTool1OK bool
		wantSynth   []string
	}{
		{
			name:        "cancel_before_tool_loop",
			match:       `"type":"message_end"`,
			nth:         1,
			cause:       context.Canceled,
			wantTool1OK: false,
			wantSynth:   []string{"c1", "c2", "c3"},
		},
		{
			name:        "cancel_mid_multitool_loop",
			match:       `"type":"tool_execution_start"`,
			nth:         2,
			cause:       context.Canceled,
			wantTool1OK: true,
			wantSynth:   []string{"c3"},
		},
		{
			name:        "timeout_mid_multitool_loop",
			match:       `"type":"tool_execution_start"`,
			nth:         2,
			cause:       context.DeadlineExceeded,
			wantTool1OK: true,
			wantSynth:   []string{"c3"},
		},
	}

	for _, fam := range families {
		for _, tc := range cases {
			t.Run(fam.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				workDir, _ := setupFixture(t)
				var resumed atomic.Bool
				var resumedMsgs []any
				srv := newStrictScoutServer(t, fam.name, fam.firstTurn, func(rawMsgs []any) {
					resumedMsgs = rawMsgs
					resumed.Store(true)
				})
				role := config.RoleConfig{
					Backend:   "scout",
					APIFamily: fam.name,
					Model:     "example-scout",
					BaseURL:   srv.URL,
					Readonly:  true,
					Tools:     []string{"read", "ls", "find"},
					MaxTurns:  4,
				}
				sess := filepath.Join(t.TempDir(), "session.jsonl")
				ctx, fail := newManualErrCtx(t.Context())
				ew := &cancelOnEventWriter{
					match:  tc.match,
					nth:    tc.nth,
					cancel: func() { fail(tc.cause) },
				}
				err := Run(ctx, Request{
					Role:        role,
					Workdir:     workDir,
					Prompt:      "inspect files",
					SessionPath: sess,
					EventWriter: ew,
				})
				if !errors.Is(err, tc.cause) {
					t.Fatalf("interrupted Run() error = %v, want %v", err, tc.cause)
				}
				msgs := readSessionJSONL(t, sess)
				if tc.wantTool1OK {
					if len(msgs) != 5 || msgs[2].Role != "tool" || msgs[2].ToolCallID != "c1" || msgs[2].IsError || !strings.Contains(msgs[2].Text, "alpha match") {
						t.Fatalf("expected c1 real result preserved, got %+v", msgs)
					}
				} else if len(msgs) != 5 {
					t.Fatalf("expected 5 repaired messages (user, assistant, 3 tool), got %d: %+v", len(msgs), msgs)
				}
				byID := make(map[string]Message)
				for _, m := range msgs {
					if m.Role == "tool" {
						byID[m.ToolCallID] = m
					}
				}
				for _, id := range tc.wantSynth {
					tm, ok := byID[id]
					if !ok || !tm.IsError || tm.Text != interruptedToolResultText {
						t.Fatalf("expected synthesized interrupted tool result for %s, got %+v (all=%+v)", id, tm, msgs)
					}
				}

				// Resume against strict validator must succeed.
				var resumeEvents bytes.Buffer
				if err := Run(t.Context(), Request{
					Role:        role,
					Workdir:     workDir,
					Prompt:      "continue after interrupt",
					SessionPath: sess,
					EventWriter: &resumeEvents,
				}); err != nil {
					t.Fatalf("resumed Run() error = %v", err)
				}
				if !resumed.Load() || !strings.Contains(resumeEvents.String(), "resumed ok") {
					t.Fatalf("expected resumed completion, resumed=%t events=%s", resumed.Load(), resumeEvents.String())
				}
				if fam.name == "anthropic" {
					if len(resumedMsgs) != 3 {
						t.Fatalf("expected 3 alternating Anthropic messages on resume, got %d: %+v", len(resumedMsgs), resumedMsgs)
					}
					last := resumedMsgs[2].(map[string]any)
					blocks := last["content"].([]any)
					if last["role"] != "user" || len(blocks) != 4 {
						t.Fatalf("expected merged [3 tool_result, text] user message, got %+v", last)
					}
					if blocks[3].(map[string]any)["type"] != "text" {
						t.Fatalf("expected trailing text block in merged user turn, got %+v", blocks)
					}
				}
			})
		}
	}
}

func TestRepairTranscriptAndLoadTimeRepair(t *testing.T) {
	t.Parallel()

	// Pure helper edge cases (does not mutate input).
	input := []Message{
		{Role: "tool", ToolCallID: "orphan-start", ToolName: "ls", Text: "drop"},
		{Role: "user", Text: "q1"},
		{Role: "tool", ToolCallID: "orphan-after-user", ToolName: "ls", Text: "drop"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "a1", Name: "read", Args: []byte(`{"path":"hello.txt"}`)},
				{ID: "a2", Name: "ls", Args: []byte(`{"path":"."}`)},
			},
		},
		{Role: "tool", ToolCallID: "unknown", ToolName: "ls", Text: "drop"},
		{Role: "tool", ToolCallID: "a2", ToolName: "ls", Text: "out-of-order-a2"},
		{Role: "tool", ToolCallID: "a2", ToolName: "ls", Text: "duplicate-a2"},
		{Role: "user", Text: "q2"},
		{Role: "assistant", Text: "plain answer"},
		{Role: "tool", ToolCallID: "orphan-after-text", ToolName: "read", Text: "drop"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "dup", Name: "read", Args: []byte(`{"path":"hello.txt"}`)},
				{ID: "dup", Name: "ls", Args: []byte(`{"path":"."}`)},
			},
		},
		{Role: "tool", ToolCallID: "dup", ToolName: "read", Text: "first-dup"},
	}
	origCopy := append([]Message(nil), input...)
	got := repairTranscript(input)
	if !reflect.DeepEqual(input, origCopy) {
		t.Fatal("repairTranscript mutated its input slice")
	}
	want := []Message{
		{Role: "user", Text: "q1"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "a1", Name: "read", Args: []byte(`{"path":"hello.txt"}`)},
				{ID: "a2", Name: "ls", Args: []byte(`{"path":"."}`)},
			},
		},
		{Role: "tool", ToolCallID: "a2", ToolName: "ls", Text: "out-of-order-a2"},
		{Role: "tool", ToolCallID: "a1", ToolName: "read", Text: interruptedToolResultText, IsError: true},
		{Role: "user", Text: "q2"},
		{Role: "assistant", Text: "plain answer"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{
				{ID: "dup", Name: "read", Args: []byte(`{"path":"hello.txt"}`)},
				{ID: "dup", Name: "ls", Args: []byte(`{"path":"."}`)},
			},
		},
		{Role: "tool", ToolCallID: "dup", ToolName: "read", Text: "first-dup"},
		{Role: "tool", ToolCallID: "dup", ToolName: "ls", Text: interruptedToolResultText, IsError: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("repairTranscript() mismatch:\n got: %+v\nwant: %+v", got, want)
	}
	if !reflect.DeepEqual(repairTranscript(got), got) {
		t.Fatal("repairTranscript is not idempotent")
	}
	if repairTranscript(nil) != nil {
		t.Fatal("repairTranscript(nil) should return nil")
	}

	// End-to-end load-time repair for trailing and mid-history poisoned session.jsonl files.
	poisonedCases := []struct {
		name string
		msgs []Message
	}{
		{
			name: "trailing_dangling",
			msgs: []Message{
				{Role: "user", Text: "first"},
				{
					Role: "assistant",
					ToolCalls: []ToolCall{
						{ID: "p1", Name: "read", Args: []byte(`{"path":"hello.txt"}`)},
						{ID: "p2", Name: "ls", Args: []byte(`{"path":"."}`)},
					},
				},
				{Role: "tool", ToolCallID: "p1", ToolName: "read", Text: "partial output"},
			},
		},
		{
			name: "mid_history_dangling_and_orphan",
			msgs: []Message{
				{Role: "tool", ToolCallID: "stray", ToolName: "ls", Text: "orphan"},
				{Role: "user", Text: "first"},
				{
					Role: "assistant",
					ToolCalls: []ToolCall{
						{ID: "p1", Name: "read", Args: []byte(`{"path":"hello.txt"}`)},
						{ID: "p2", Name: "ls", Args: []byte(`{"path":"."}`)},
					},
				},
				{Role: "user", Text: "prior failed continue"},
			},
		},
	}

	for _, family := range []string{"openai", "anthropic"} {
		for _, pc := range poisonedCases {
			t.Run(family+"/"+pc.name, func(t *testing.T) {
				t.Parallel()
				workDir, _ := setupFixture(t)
				var callCount atomic.Int32
				var capturedMsgs []any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body map[string]any
					if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
						http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
						return
					}
					rawMsgs, _ := body["messages"].([]any)
					var verr error
					if family == "openai" {
						verr = validateOpenAIMessages(rawMsgs)
					} else {
						verr = validateAnthropicMessages(rawMsgs)
					}
					if verr != nil {
						http.Error(w, verr.Error(), http.StatusBadRequest)
						return
					}
					capturedMsgs = rawMsgs
					callCount.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if family == "openai" {
						_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"repaired ok"}}],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}`))
					} else {
						_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"repaired ok"}],"usage":{"input_tokens":4,"output_tokens":3}}`))
					}
				}))
				defer srv.Close()

				sess := filepath.Join(t.TempDir(), "session.jsonl")
				writeSessionJSONL(t, sess, pc.msgs)

				var events bytes.Buffer
				if err := Run(t.Context(), Request{
					Role: config.RoleConfig{
						Backend:   "scout",
						APIFamily: family,
						Model:     "example-scout",
						BaseURL:   srv.URL,
						Readonly:  true,
						Tools:     []string{"read", "ls"},
						MaxTurns:  4,
					},
					Workdir:     workDir,
					Prompt:      "resume poisoned session",
					SessionPath: sess,
					EventWriter: &events,
				}); err != nil {
					t.Fatalf("Run() on poisoned session failed: %v", err)
				}
				if callCount.Load() != 1 || !strings.Contains(events.String(), "repaired ok") {
					t.Fatalf("expected 1 successful upstream call, calls=%d events=%s", callCount.Load(), events.String())
				}
				if family == "anthropic" {
					// Ensure all roles strictly alternate and no tool_result is orphaned.
					if len(capturedMsgs) != 3 {
						t.Fatalf("expected 3 alternating Anthropic messages, got %d: %+v", len(capturedMsgs), capturedMsgs)
					}
				}
				persisted := readSessionJSONL(t, sess)
				if err := validatePersistedPairs(persisted); err != nil {
					t.Fatalf("persisted session invalid after resume: %v (%+v)", err, persisted)
				}
			})
		}
	}
}

func validatePersistedPairs(msgs []Message) error {
	pending := make(map[string]bool)
	for _, m := range msgs {
		if m.Role == "tool" {
			if !pending[m.ToolCallID] {
				return errors.New("orphaned or duplicate tool message " + m.ToolCallID)
			}
			delete(pending, m.ToolCallID)
			continue
		}
		if len(pending) > 0 {
			return errors.New("unanswered tool_calls in persisted session")
		}
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				pending[tc.ID] = true
			}
		}
	}
	if len(pending) > 0 {
		return errors.New("trailing unanswered tool_calls in persisted session")
	}
	return nil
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
