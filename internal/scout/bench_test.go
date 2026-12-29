package scout

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/subagent-guard/internal/config"
)

func BenchmarkScoutColdStartAndToolLoop(b *testing.B) {
	workDir := b.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "sample.txt"), []byte("alpha\nbeta\ngamma\n"), 0o600); err != nil {
		b.Fatal(err)
	}

	var toggle atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if toggle.Add(1)%2 == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"t1","type":"function","function":{"name":"read","arguments":"{\"path\":\"sample.txt\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	}))
	defer srv.Close()

	role := config.RoleConfig{
		Backend:   "scout",
		APIFamily: "openai",
		Model:     "bench-model",
		BaseURL:   srv.URL + "/v1",
		Readonly:  true,
		Tools:     []string{"read", "grep", "find", "ls"},
		MaxTurns:  4,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := Run(b.Context(), Request{
			Role:        role,
			Workdir:     workDir,
			Prompt:      "read sample.txt",
			EventWriter: io.Discard,
			HTTPClient:  srv.Client(),
		}); err != nil {
			b.Fatal(err)
		}
	}
}
