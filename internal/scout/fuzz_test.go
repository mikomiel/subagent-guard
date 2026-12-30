package scout

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzLoadSession(f *testing.F) {
	f.Add([]byte("{\"role\":\"user\",\"text\":\"hi\"}\n"))
	f.Add([]byte("{\"role\":\"assistant\",\"tool_calls\":[{\"id\":\"1\",\"name\":\"read\",\"args\":{\"path\":\"x\"}}]}\n{\"role\":\"tool\",\"tool_call_id\":\"1\",\"tool_name\":\"read\",\"text\":\"data\"}\n"))
	f.Add([]byte("{}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		path := filepath.Join(t.TempDir(), "session.jsonl")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = loadSession(path)
	})
}
