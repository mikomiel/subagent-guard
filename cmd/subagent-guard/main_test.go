package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mikomiel/subagent-guard/internal/buildinfo"
)

func TestRun(t *testing.T) {
	t.Parallel()

	wantVersion := buildinfo.Version()

	tests := []struct {
		name        string
		args        []string
		wantCode    int
		wantVersion bool
		wantHelpOut bool
		wantErrOut  bool
	}{
		{
			name:        "double dash version flag",
			args:        []string{"--version"},
			wantCode:    0,
			wantVersion: true,
		},
		{
			name:        "single dash version flag",
			args:        []string{"-version"},
			wantCode:    0,
			wantVersion: true,
		},
		{
			name:        "version subcommand",
			args:        []string{"version"},
			wantCode:    0,
			wantVersion: true,
		},
		{
			name:        "double dash help flag",
			args:        []string{"--help"},
			wantCode:    0,
			wantHelpOut: true,
		},
		{
			name:        "short help flag",
			args:        []string{"-h"},
			wantCode:    0,
			wantHelpOut: true,
		},
		{
			name:       "no arguments",
			args:       nil,
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "unknown flag",
			args:       []string{"--unknown"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "unknown subcommand",
			args:       []string{"nope"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "version flag with extra args",
			args:       []string{"--version", "extra"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "version subcommand with extra args",
			args:       []string{"version", "extra"},
			wantCode:   2,
			wantErrOut: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			got := run(context.Background(), tc.args, &stdout, &stderr)
			if got != tc.wantCode {
				t.Fatalf("run(%v) = %d, want %d (stdout=%q stderr=%q)",
					tc.args, got, tc.wantCode, stdout.String(), stderr.String())
			}

			if tc.wantVersion {
				if stderr.Len() != 0 {
					t.Fatalf("expected empty stderr, got %q", stderr.String())
				}
				raw := stdout.String()
				if strings.Count(raw, "\n") != 1 || !strings.HasSuffix(raw, "\n") {
					t.Fatalf("expected single-line JSON output, got %q", raw)
				}
				var parsed versionOutput
				if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
					t.Fatalf("invalid JSON %q: %v", raw, err)
				}
				if parsed.Name != "subagent-guard" || parsed.Version != wantVersion {
					t.Fatalf("parsed = %+v, want name=subagent-guard version=%q", parsed, wantVersion)
				}
				return
			}

			if tc.wantHelpOut {
				if stderr.Len() != 0 {
					t.Fatalf("expected empty stderr, got %q", stderr.String())
				}
				if !strings.Contains(stdout.String(), "Usage: subagent-guard") {
					t.Fatalf("expected usage on stdout, got %q", stdout.String())
				}
				return
			}

			if tc.wantErrOut {
				if stdout.Len() != 0 {
					t.Fatalf("expected empty stdout, got %q", stdout.String())
				}
				if stderr.Len() == 0 {
					t.Fatal("expected diagnostic message on stderr")
				}
			}
		})
	}
}

func TestRunCancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var stdout, stderr bytes.Buffer
	got := run(ctx, []string{"--version"}, &stdout, &stderr)
	if got != 1 {
		t.Fatalf("run(cancelled) = %d, want 1", got)
	}
	if stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("unexpected streams stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
