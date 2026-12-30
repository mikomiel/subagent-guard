package hooks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
)

func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPreStartAllowDenyAndTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	dump := filepath.Join(t.TempDir(), "stdin.json")
	allowHook := writeScript(t, "#!/bin/sh\nset -eu\nprintf '%s' \"$#\" > \""+dump+".argc\"\ncat > \""+dump+"\"\n")
	r := &Runner{Config: config.HooksConfig{PreStart: allowHook, TimeoutS: 5}}
	status, err := r.RunPreStart(context.Background(), PreStartEvent{
		RunID:    "run1",
		Role:     "scout",
		Backend:  "pi",
		Workdir:  "/workspace/example",
		Readonly: true,
		Tools:    []string{"read"},
	})
	if err != nil || status != StatusPassed {
		t.Fatalf("RunPreStart allow: status=%s err=%v", status, err)
	}
	argc, err := os.ReadFile(dump + ".argc")
	if err != nil || string(argc) != "0" {
		t.Fatalf("expected 0 argv args to hook, got %q err=%v", string(argc), err)
	}
	stdin, err := os.ReadFile(dump)
	if err != nil || !strings.Contains(string(stdin), `"event":"pre_start"`) || !strings.Contains(string(stdin), `"/workspace/example"`) {
		t.Fatalf("unexpected pre_start stdin JSON: %q err=%v", string(stdin), err)
	}

	denyHook := writeScript(t, "#!/bin/sh\necho denied-by-policy >&2\nexit 23\n")
	denyRunner := &Runner{Config: config.HooksConfig{PreStart: denyHook, TimeoutS: 5}}
	status, err = denyRunner.RunPreStart(context.Background(), PreStartEvent{RunID: "run2"})
	if status != StatusFailed || !errors.Is(err, ErrHookFailed) || !strings.Contains(err.Error(), "denied-by-policy") {
		t.Fatalf("RunPreStart deny: status=%s err=%v", status, err)
	}

	hangHook := writeScript(t, "#!/bin/sh\ntrap '' TERM\nsleep 60\n")
	hangRunner := &Runner{Config: config.HooksConfig{PreStart: hangHook, TimeoutS: 1}, Grace: 150 * time.Millisecond}
	start := time.Now()
	status, err = hangRunner.RunPreStart(context.Background(), PreStartEvent{RunID: "run3"})
	if status != StatusFailed || !errors.Is(err, ErrHookFailed) {
		t.Fatalf("RunPreStart timeout: status=%s err=%v", status, err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("timeout hook took too long: %v", time.Since(start))
	}
}

func TestPostExitSuccessAndFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	dump := filepath.Join(t.TempDir(), "post.json")
	okHook := writeScript(t, "#!/bin/sh\nset -eu\ncat > \""+dump+"\"\n")
	r := &Runner{Config: config.HooksConfig{PostExit: okHook, TimeoutS: 5}}
	status, err := r.RunPostExit(context.Background(), PostExitEvent{
		RunID:        "run1",
		Role:         "implementer",
		Backend:      "command",
		Workdir:      "/workspace/example",
		State:        "completed",
		ExitCode:     0,
		ExitState:    procgroup.ExitProven,
		ChangedPaths: []string{"file.txt"},
		DiffStat:     "1 file changed",
	})
	if err != nil || status != StatusPassed {
		t.Fatalf("RunPostExit ok: status=%s err=%v", status, err)
	}
	raw, err := os.ReadFile(dump)
	if err != nil || !strings.Contains(string(raw), `"event":"post_exit"`) || !strings.Contains(string(raw), `"file.txt"`) || !strings.Contains(string(raw), `"exit_state":"proven"`) {
		t.Fatalf("unexpected post_exit stdin JSON: %q err=%v", string(raw), err)
	}

	failHook := writeScript(t, "#!/bin/sh\necho audit-failed >&2\nexit 9\n")
	failRunner := &Runner{Config: config.HooksConfig{PostExit: failHook, TimeoutS: 5}}
	status, err = failRunner.RunPostExit(context.Background(), PostExitEvent{RunID: "run2", ExitState: procgroup.ExitProven})
	if status != StatusFailed || !errors.Is(err, ErrHookFailed) || !strings.Contains(err.Error(), "audit-failed") {
		t.Fatalf("RunPostExit fail: status=%s err=%v", status, err)
	}
}

func TestHooksRejectNonAbsoluteAndNonRegularPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}

	tmp := t.TempDir()
	script := filepath.Join(tmp, "hook.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(tmp)
	t.Setenv("PATH", tmp+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{name: "relative path", path: "./hook.sh", want: "must be absolute"},
		{name: "bare PATH name", path: "hook.sh", want: "must be absolute"},
		{name: "root directory", path: "/", want: "must be absolute"},
		{name: "directory path", path: tmp, want: "not a regular file"},
	} {
		r := &Runner{Config: config.HooksConfig{PreStart: tc.path, TimeoutS: 5}}
		status, err := r.RunPreStart(context.Background(), PreStartEvent{RunID: "run-bad"})
		if status != StatusFailed || !errors.Is(err, ErrHookFailed) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: status=%s err=%v, want ErrHookFailed containing %q", tc.name, status, err, tc.want)
		}
	}
}
