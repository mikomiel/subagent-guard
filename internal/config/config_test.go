package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseValidAndDefaults(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"roles": {
			"scout": {
				"backend": "pi",
				"provider": "example",
				"model": "example-model",
				"effort": "low",
				"readonly": true,
				"tools": ["read", "grep_files", "find-1.0"]
			},
			"worker": {
				"backend": "command",
				"command": ["/bin/sh", "-c", "echo ok"],
				"max_heap_mb": 256,
				"timeout_s": 45
			}
		}
	}`)

	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.MaxConcurrent != DefaultMaxConcurrent {
		t.Fatalf("MaxConcurrent = %d, want %d", cfg.MaxConcurrent, DefaultMaxConcurrent)
	}
	if cfg.MinAvailableMB != DefaultMinAvailableMB {
		t.Fatalf("MinAvailableMB = %d, want %d", cfg.MinAvailableMB, DefaultMinAvailableMB)
	}
	if cfg.MaxOutputBytes != DefaultMaxOutputBytes {
		t.Fatalf("MaxOutputBytes = %d, want %d", cfg.MaxOutputBytes, DefaultMaxOutputBytes)
	}
	if cfg.GracePeriodMS != DefaultGracePeriodMS {
		t.Fatalf("GracePeriodMS = %d, want %d", cfg.GracePeriodMS, DefaultGracePeriodMS)
	}
	if cfg.MaxRetainedRuns != DefaultMaxRetainedRuns {
		t.Fatalf("MaxRetainedRuns = %d, want %d", cfg.MaxRetainedRuns, DefaultMaxRetainedRuns)
	}
	if cfg.RunRetentionHours != DefaultRunRetentionHours {
		t.Fatalf("RunRetentionHours = %d, want %d", cfg.RunRetentionHours, DefaultRunRetentionHours)
	}
	if cfg.CgroupMemoryMax {
		t.Fatal("CgroupMemoryMax = true, want false")
	}
	if cfg.EffectiveStateDir() != DefaultStateDir() {
		t.Fatalf("EffectiveStateDir() = %q, want %q", cfg.EffectiveStateDir(), DefaultStateDir())
	}

	scout := cfg.Roles["scout"]
	if scout.MaxHeapMB != DefaultMaxHeapMB || scout.TimeoutS != DefaultTimeoutS || !scout.Readonly {
		t.Fatalf("unexpected scout role: %+v", scout)
	}
	worker := cfg.Roles["worker"]
	if worker.Backend != "command" || len(worker.Command) != 3 || worker.MaxHeapMB != 256 || worker.TimeoutS != 45 {
		t.Fatalf("unexpected worker role: %+v", worker)
	}
}

func TestParseZeroAppliesDefaults(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"max_concurrent": 0,
		"min_available_mb": 0,
		"max_output_bytes": 0,
		"grace_period_ms": 0,
		"max_retained_runs": 0,
		"run_retention_hours": 0,
		"roles": {
			"runner": {
				"backend": "pi",
				"max_heap_mb": 0,
				"timeout_s": 0
			}
		}
	}`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if cfg.MaxConcurrent != DefaultMaxConcurrent || cfg.MinAvailableMB != DefaultMinAvailableMB ||
		cfg.MaxOutputBytes != DefaultMaxOutputBytes || cfg.GracePeriodMS != DefaultGracePeriodMS ||
		cfg.MaxRetainedRuns != DefaultMaxRetainedRuns || cfg.RunRetentionHours != DefaultRunRetentionHours {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	r := cfg.Roles["runner"]
	if r.MaxHeapMB != DefaultMaxHeapMB || r.TimeoutS != DefaultTimeoutS {
		t.Fatalf("role defaults not applied: %+v", r)
	}
}

func TestParseRejections(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "empty input",
			raw:  "",
			want: "JSON object",
		},
		{
			name: "null root",
			raw:  "null",
			want: "JSON object",
		},
		{
			name: "array root",
			raw:  "[]",
			want: "JSON object",
		},
		{
			name: "unknown top-level field",
			raw:  `{"extra":true,"roles":{"a":{"backend":"pi"}}}`,
			want: "decode config",
		},
		{
			name: "unknown role field",
			raw:  `{"roles":{"a":{"backend":"pi","nope":1}}}`,
			want: "decode role",
		},
		{
			name: "duplicate top-level key",
			raw:  `{"max_concurrent":2,"max_concurrent":3,"roles":{"a":{"backend":"pi"}}}`,
			want: "decode config",
		},
		{
			name: "duplicate role key",
			raw:  `{"roles":{"a":{"backend":"pi"},"a":{"backend":"pi"}}}`,
			want: "duplicate object member name",
		},
		{
			name: "missing roles",
			raw:  `{}`,
			want: "roles is required",
		},
		{
			name: "empty roles",
			raw:  `{"roles":{}}`,
			want: "at least one role",
		},
		{
			name: "null roles",
			raw:  `{"roles":null}`,
			want: "roles must not be null",
		},
		{
			name: "null role entry",
			raw:  `{"roles":{"a":null}}`,
			want: "must be a JSON object",
		},
		{
			name: "null max_concurrent",
			raw:  `{"max_concurrent":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "max_concurrent must not be null",
		},
		{
			name: "null min_available_mb",
			raw:  `{"min_available_mb":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "min_available_mb must not be null",
		},
		{
			name: "null max_heap_mb",
			raw:  `{"roles":{"a":{"backend":"pi","max_heap_mb":null}}}`,
			want: "max_heap_mb must not be null",
		},
		{
			name: "null timeout_s",
			raw:  `{"roles":{"a":{"backend":"pi","timeout_s":null}}}`,
			want: "timeout_s must not be null",
		},
		{
			name: "null state_dir",
			raw:  `{"state_dir":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "state_dir must not be null",
		},
		{
			name: "null cgroup_memory_max",
			raw:  `{"cgroup_memory_max":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "cgroup_memory_max must not be null",
		},
		{
			name: "negative max_concurrent",
			raw:  `{"max_concurrent":-1,"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "negative min_available_mb",
			raw:  `{"min_available_mb":-1,"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "negative max_output_bytes",
			raw:  `{"max_output_bytes":-1,"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "negative grace_period_ms",
			raw:  `{"grace_period_ms":-1,"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "negative max_heap_mb",
			raw:  `{"roles":{"a":{"backend":"pi","max_heap_mb":-1}}}`,
			want: "negative",
		},
		{
			name: "negative timeout_s",
			raw:  `{"roles":{"a":{"backend":"pi","timeout_s":-1}}}`,
			want: "negative",
		},
		{
			name: "max_concurrent too high",
			raw:  `{"max_concurrent":65,"roles":{"a":{"backend":"pi"}}}`,
			want: "<= 64",
		},
		{
			name: "min_available_mb too low",
			raw:  `{"min_available_mb":32,"roles":{"a":{"backend":"pi"}}}`,
			want: ">= 64",
		},
		{
			name: "max_output_bytes too low",
			raw:  `{"max_output_bytes":512,"roles":{"a":{"backend":"pi"}}}`,
			want: ">= 1024",
		},
		{
			name: "max_output_bytes too high",
			raw:  `{"max_output_bytes":16777217,"roles":{"a":{"backend":"pi"}}}`,
			want: "<= 16777216",
		},
		{
			name: "grace_period_ms too low",
			raw:  `{"grace_period_ms":10,"roles":{"a":{"backend":"pi"}}}`,
			want: ">= 50",
		},
		{
			name: "grace_period_ms too high",
			raw:  `{"grace_period_ms":60001,"roles":{"a":{"backend":"pi"}}}`,
			want: "<= 60000",
		},
		{
			name: "null max_retained_runs",
			raw:  `{"max_retained_runs":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "max_retained_runs must not be null",
		},
		{
			name: "negative max_retained_runs",
			raw:  `{"max_retained_runs":-1,"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "max_retained_runs too high",
			raw:  `{"max_retained_runs":10001,"roles":{"a":{"backend":"pi"}}}`,
			want: "<= 10000",
		},
		{
			name: "null run_retention_hours",
			raw:  `{"run_retention_hours":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "run_retention_hours must not be null",
		},
		{
			name: "negative run_retention_hours",
			raw:  `{"run_retention_hours":-1,"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "run_retention_hours too high",
			raw:  `{"run_retention_hours":8761,"roles":{"a":{"backend":"pi"}}}`,
			want: "<= 8760",
		},
		{
			name: "max_heap_mb too low",
			raw:  `{"roles":{"a":{"backend":"pi","max_heap_mb":32}}}`,
			want: ">= 64",
		},
		{
			name: "timeout_s too high",
			raw:  `{"roles":{"a":{"backend":"pi","timeout_s":86401}}}`,
			want: "<= 86400",
		},
		{
			name: "invalid role name uppercase",
			raw:  `{"roles":{"Scout":{"backend":"pi"}}}`,
			want: "invalid role name",
		},
		{
			name: "invalid role name dash prefix",
			raw:  `{"roles":{"-bad":{"backend":"pi"}}}`,
			want: "invalid role name",
		},
		{
			name: "invalid backend",
			raw:  `{"roles":{"a":{"backend":"shell"}}}`,
			want: "backend must be",
		},
		{
			name: "command missing for command backend",
			raw:  `{"roles":{"a":{"backend":"command"}}}`,
			want: "command is required",
		},
		{
			name: "command forbidden for pi backend",
			raw:  `{"roles":{"a":{"backend":"pi","command":["pi"]}}}`,
			want: "command is forbidden",
		},
		{
			name: "invalid effort",
			raw:  `{"roles":{"a":{"backend":"pi","effort":"extreme"}}}`,
			want: "effort must be",
		},
		{
			name: "invalid tool name",
			raw:  `{"roles":{"a":{"backend":"pi","tools":["read;rm"]}}}`,
			want: "invalid tool name",
		},
		{
			name: "whitespace state_dir",
			raw:  `{"state_dir":"   ","roles":{"a":{"backend":"pi"}}}`,
			want: "whitespace",
		},
		{
			name: "relative state_dir rejected",
			raw:  `{"state_dir":"rel/state","roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "root state_dir rejected",
			raw:  `{"state_dir":"/","roles":{"a":{"backend":"pi"}}}`,
			want: `must not be "/"`,
		},
		{
			name: "null sandbox",
			raw:  `{"sandbox":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "sandbox must not be null",
		},
		{
			name: "sandbox fallback allow rejected",
			raw:  `{"sandbox":{"fallback":"allow"},"roles":{"a":{"backend":"pi"}}}`,
			want: `sandbox.fallback must be "fail"`,
		},
		{
			name: "sandbox bwrap_path relative rejected",
			raw:  `{"sandbox":{"bwrap_path":"bin/bwrap"},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "sandbox pi_models_path relative rejected",
			raw:  `{"sandbox":{"pi_models_path":"models.json"},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "sandbox pi_models_path root rejected",
			raw:  `{"sandbox":{"pi_models_path":"/"},"roles":{"a":{"backend":"pi"}}}`,
			want: `must not be "/"`,
		},
		{
			name: "sandbox pi_models_path null rejected",
			raw:  `{"sandbox":{"pi_models_path":null},"roles":{"a":{"backend":"pi"}}}`,
			want: "pi_models_path must not be null",
		},
		{
			name: "sandbox pi_models_path newline rejected",
			raw:  `{"sandbox":{"pi_models_path":"/etc/pi/models.json\n"},"roles":{"a":{"backend":"pi"}}}`,
			want: "CR/LF",
		},
		{
			name: "sandbox pi_models_path nul rejected",
			raw:  `{"sandbox":{"pi_models_path":"/etc/pi/\u0000models.json"},"roles":{"a":{"backend":"pi"}}}`,
			want: "NUL",
		},
		{
			name: "role binary relative rejected",
			raw:  `{"roles":{"a":{"backend":"pi","binary":"bin/pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "role binary root rejected",
			raw:  `{"roles":{"a":{"backend":"pi","binary":"/"}}}`,
			want: `must not be "/"`,
		},
		{
			name: "role binary null rejected",
			raw:  `{"roles":{"a":{"backend":"pi","binary":null}}}`,
			want: "binary must not be null",
		},
		{
			name: "role binary newline rejected",
			raw:  `{"roles":{"a":{"backend":"pi","binary":"/usr/local/bin/pi\r\n"}}}`,
			want: "CR/LF",
		},
		{
			name: "role binary nul rejected",
			raw:  `{"roles":{"a":{"backend":"pi","binary":"/usr/local/bin/\u0000pi"}}}`,
			want: "NUL",
		},
		{
			name: "role binary on command rejected",
			raw:  `{"roles":{"a":{"backend":"command","command":["/bin/true"],"binary":"/usr/local/bin/pi"}}}`,
			want: `only valid for backend "pi"`,
		},
		{
			name: "role binary on scout rejected",
			raw:  `{"roles":{"a":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","binary":"/usr/local/bin/pi"}}}`,
			want: `only valid for backend "pi"`,
		},
		{
			name: "sandbox read_only_binds relative rejected",
			raw:  `{"sandbox":{"read_only_binds":["etc/ssl"]},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "sandbox read_only_binds root rejected",
			raw:  `{"sandbox":{"read_only_binds":["/"]},"roles":{"a":{"backend":"pi"}}}`,
			want: `must not be "/"`,
		},
		{
			name: "sandbox allowed_workdir_roots relative rejected",
			raw:  `{"sandbox":{"allowed_workdir_roots":["work"]},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "sandbox allowed_workdir_roots system prefix rejected",
			raw:  `{"sandbox":{"allowed_workdir_roots":["/etc/app"]},"roles":{"a":{"backend":"pi"}}}`,
			want: "system root",
		},
		{
			name: "sandbox allowed_workdir_roots tmp rejected",
			raw:  `{"sandbox":{"allowed_workdir_roots":["/tmp"]},"roles":{"a":{"backend":"pi"}}}`,
			want: "system root",
		},
		{
			name: "sandbox invalid env_allowlist name",
			raw:  `{"sandbox":{"env_allowlist":["1BAD"]},"roles":{"a":{"backend":"pi"}}}`,
			want: "invalid environment variable name",
		},
		{
			name: "role invalid env_allowlist name",
			raw:  `{"roles":{"a":{"backend":"pi","env_allowlist":["BAD=VAL"]}}}`,
			want: "invalid environment variable name",
		},
		{
			name: "role null allow_network",
			raw:  `{"roles":{"a":{"backend":"pi","allow_network":null}}}`,
			want: "allow_network must not be null",
		},
		{
			name: "null hooks",
			raw:  `{"hooks":null,"roles":{"a":{"backend":"pi"}}}`,
			want: "hooks must not be null",
		},
		{
			name: "negative hooks timeout_s",
			raw:  `{"hooks":{"timeout_s":-1},"roles":{"a":{"backend":"pi"}}}`,
			want: "negative",
		},
		{
			name: "hooks timeout_s above max",
			raw:  `{"hooks":{"timeout_s":601},"roles":{"a":{"backend":"pi"}}}`,
			want: "<= 600",
		},
		{
			name: "hooks pre_start whitespace only",
			raw:  `{"hooks":{"pre_start":"   "},"roles":{"a":{"backend":"pi"}}}`,
			want: "whitespace",
		},
		{
			name: "hooks pre_start relative rejected",
			raw:  `{"hooks":{"pre_start":"./pre.sh"},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "hooks pre_start bare name rejected",
			raw:  `{"hooks":{"pre_start":"pre.sh"},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "hooks post_exit relative rejected",
			raw:  `{"hooks":{"post_exit":"hooks/post.sh"},"roles":{"a":{"backend":"pi"}}}`,
			want: "must be an absolute path",
		},
		{
			name: "hooks post_exit root rejected",
			raw:  `{"hooks":{"post_exit":"/"},"roles":{"a":{"backend":"pi"}}}`,
			want: `must not be "/"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(tc.raw))
			if err == nil {
				t.Fatalf("Parse(%s) succeeded, want error containing %q", tc.raw, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse() error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestParseAndLoadFileOversized(t *testing.T) {
	t.Parallel()

	big := append([]byte(`{"roles":{"a":{"backend":"pi","model":"`), bytes.Repeat([]byte("x"), MaxConfigBytes)...)
	big = append(big, []byte(`"}}}`)...)
	if _, err := Parse(big); err == nil {
		t.Fatal("Parse(oversized) succeeded, want error")
	}

	p := filepath.Join(t.TempDir(), "big.json")
	if err := os.WriteFile(p, big, 0o600); err != nil {
		t.Fatalf("write oversized config: %v", err)
	}
	if _, err := LoadFile(p); err == nil {
		t.Fatal("LoadFile(oversized) succeeded, want error")
	}
}

func TestParseScoutBackend(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"roles": {
			"oa": {
				"backend": "scout",
				"provider": "openai",
				"model": "example-scout",
				"base_url": "https://api.example.test/v1/",
				"api_key_env": "EXAMPLE_API_KEY"
			},
			"an": {
				"backend": "scout",
				"api_family": "anthropic",
				"model": "example-claude",
				"base_url": "http://127.0.0.1:8080",
				"tools": ["read", "grep"],
				"max_turns": 8,
				"max_heap_mb": 128
			}
		}
	}`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() scout error = %v", err)
	}
	oa := cfg.Roles["oa"]
	if oa.APIFamily != "openai" || !oa.Readonly || oa.MaxHeapMB != DefaultScoutMaxHeapMB || oa.MaxTurns != DefaultScoutMaxTurns {
		t.Fatalf("unexpected openai scout defaults: %+v", oa)
	}
	if oa.BaseURL != "https://api.example.test/v1" || len(oa.Tools) != 4 {
		t.Fatalf("unexpected openai scout fields: %+v", oa)
	}
	an := cfg.Roles["an"]
	if an.APIFamily != "anthropic" || !an.Readonly || an.MaxTurns != 8 || an.MaxHeapMB != 128 || len(an.Tools) != 2 {
		t.Fatalf("unexpected anthropic scout fields: %+v", an)
	}

	rejects := []struct {
		name string
		raw  string
		want string
	}{
		{"readonly false", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","readonly":false}}}`, "readonly must be true"},
		{"remote http", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"http://api.example.test/v1"}}}`, "https"},
		{"embedded userinfo", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://user:pass@api.example.test/v1"}}}`, "userinfo"},
		{"disallowed tool bash", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","tools":["bash"]}}}`, "forbidden"},
		{"disallowed tool write", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","tools":["read","write"]}}}`, "forbidden"},
		{"missing model", `{"roles":{"s":{"backend":"scout","api_family":"openai","base_url":"https://api.example.test/v1"}}}`, "model is required"},
		{"missing base_url", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m"}}}`, "base_url is required"},
		{"missing api_family", `{"roles":{"s":{"backend":"scout","provider":"custom","model":"m","base_url":"https://api.example.test/v1"}}}`, "api_family is required"},
		{"command forbidden on scout", `{"roles":{"s":{"backend":"scout","command":["/bin/sh"],"api_family":"openai","model":"m","base_url":"https://api.example.test/v1"}}}`, "command is forbidden"},
		{"raw api_key rejected", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","api_key":"secret"}}}`, "decode role"},
		{"max_turns too high", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","max_turns":65}}}`, "<= 64"},
		{"negative max_turns", `{"roles":{"s":{"backend":"scout","api_family":"openai","model":"m","base_url":"https://api.example.test/v1","max_turns":-1}}}`, "negative"},
		{"max_turns 0 on pi rejected", `{"roles":{"p":{"backend":"pi","max_turns":0}}}`, "only valid for backend"},
		{"api_family on pi rejected", `{"roles":{"p":{"backend":"pi","api_family":"openai"}}}`, "only valid for backend"},
		{"base_url on command rejected", `{"roles":{"c":{"backend":"command","command":["/bin/true"],"base_url":"https://api.example.test/v1"}}}`, "only valid for backend"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err=%v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestParseSandboxDefaults(t *testing.T) {
	t.Parallel()

	omitted, err := Parse([]byte(`{"roles":{"a":{"backend":"pi"}}}`))
	if err != nil {
		t.Fatalf("omitted sandbox error = %v", err)
	}
	if omitted.Sandbox.Enabled || omitted.Sandbox.Fallback != "fail" || omitted.Hooks.TimeoutS != DefaultHookTimeoutS {
		t.Fatalf("unexpected omitted defaults: sandbox=%+v hooks=%+v", omitted.Sandbox, omitted.Hooks)
	}

	present, err := Parse([]byte(`{"sandbox":{"pi_models_path":"/usr/local/share/example//models.json"},"roles":{"a":{"backend":"pi","binary":"/usr/local/share/example//pi","allow_network":true,"env_allowlist":["EXAMPLE_KEY"]}}}`))
	if err != nil {
		t.Fatalf("present sandbox error = %v", err)
	}
	if !present.Sandbox.Enabled || present.Sandbox.Fallback != "fail" || present.Sandbox.AllowNetwork {
		t.Fatalf("unexpected present sandbox defaults: %+v", present.Sandbox)
	}
	if present.Sandbox.PiModelsPath != "/usr/local/share/example/models.json" {
		t.Fatalf("PiModelsPath = %q, want cleaned path", present.Sandbox.PiModelsPath)
	}
	if present.Roles["a"].Binary != "/usr/local/share/example/pi" {
		t.Fatalf("Binary = %q, want cleaned path", present.Roles["a"].Binary)
	}
	if present.Roles["a"].AllowNetwork == nil || !*present.Roles["a"].AllowNetwork {
		t.Fatalf("expected role allow_network=true override, got %+v", present.Roles["a"].AllowNetwork)
	}

	disabled, err := Parse([]byte(`{"sandbox":{"enabled":false},"roles":{"a":{"backend":"pi"}}}`))
	if err != nil {
		t.Fatalf("disabled sandbox error = %v", err)
	}
	if disabled.Sandbox.Enabled {
		t.Fatalf("expected disabled sandbox, got %+v", disabled.Sandbox)
	}
}

func TestLoadExampleConfig(t *testing.T) {
	t.Parallel()

	cfg, err := LoadFile(filepath.Join("..", "..", "examples", "subagent-guard.json"))
	if err != nil {
		t.Fatalf("LoadFile(examples/subagent-guard.json) error = %v", err)
	}
	if cfg.MaxConcurrent != 3 || cfg.MinAvailableMB != 1024 || cfg.MaxOutputBytes != 65536 {
		t.Fatalf("unexpected example limits: %+v", cfg)
	}
	if !cfg.Sandbox.Enabled || cfg.Sandbox.Fallback != "fail" || cfg.Sandbox.AllowNetwork {
		t.Fatalf("unexpected example sandbox config: %+v", cfg.Sandbox)
	}
	if cfg.Hooks.TimeoutS != 30 {
		t.Fatalf("unexpected example hooks timeout: %+v", cfg.Hooks)
	}
	scout, ok := cfg.Roles["scout"]
	if !ok || !scout.Readonly || scout.Backend != "pi" {
		t.Fatalf("unexpected scout role: %+v (ok=%t)", scout, ok)
	}
	impl, ok := cfg.Roles["implementer"]
	if !ok || impl.Readonly || impl.Backend != "pi" {
		t.Fatalf("unexpected implementer role: %+v (ok=%t)", impl, ok)
	}
}

func TestParseRetentionSettings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		raw       string
		wantRuns  int
		wantHours int
	}{
		{
			name:      "minimum valid bounds",
			raw:       `{"max_retained_runs":1,"run_retention_hours":1,"roles":{"a":{"backend":"pi"}}}`,
			wantRuns:  1,
			wantHours: 1,
		},
		{
			name:      "maximum valid bounds",
			raw:       `{"max_retained_runs":10000,"run_retention_hours":8760,"roles":{"a":{"backend":"pi"}}}`,
			wantRuns:  10000,
			wantHours: 8760,
		},
		{
			name:      "custom values",
			raw:       `{"max_retained_runs":50,"run_retention_hours":24,"roles":{"a":{"backend":"pi"}}}`,
			wantRuns:  50,
			wantHours: 24,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := Parse([]byte(tc.raw))
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if cfg.MaxRetainedRuns != tc.wantRuns || cfg.RunRetentionHours != tc.wantHours {
				t.Fatalf("got retained=%d hours=%d, want %d/%d", cfg.MaxRetainedRuns, cfg.RunRetentionHours, tc.wantRuns, tc.wantHours)
			}
		})
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"roles":{"scout":{"backend":"pi"}}}`))
	f.Add([]byte(`{"max_concurrent":-1,"roles":{"a":{"backend":"pi"}}}`))
	f.Add([]byte(`{"roles":{"a":{"backend":"command","command":["/bin/true"]}}}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{`))

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := Parse(data)
		if err != nil {
			return
		}
		if len(cfg.Roles) == 0 {
			t.Fatal("Parse returned empty Roles without error")
		}
		if cfg.MaxConcurrent < minConcurrent || cfg.MaxConcurrent > maxConcurrent {
			t.Fatalf("MaxConcurrent out of bounds: %d", cfg.MaxConcurrent)
		}
		if cfg.MinAvailableMB < minAvailableMB {
			t.Fatalf("MinAvailableMB out of bounds: %d", cfg.MinAvailableMB)
		}
		if cfg.MaxOutputBytes < minOutputBytes || cfg.MaxOutputBytes > maxOutputBytes {
			t.Fatalf("MaxOutputBytes out of bounds: %d", cfg.MaxOutputBytes)
		}
		if cfg.GracePeriodMS < minGraceMS || cfg.GracePeriodMS > maxGraceMS {
			t.Fatalf("GracePeriodMS out of bounds: %d", cfg.GracePeriodMS)
		}
		if cfg.MaxRetainedRuns < minMaxRetainedRuns || cfg.MaxRetainedRuns > maxMaxRetainedRuns {
			t.Fatalf("MaxRetainedRuns out of bounds: %d", cfg.MaxRetainedRuns)
		}
		if cfg.RunRetentionHours < minRunRetentionHours || cfg.RunRetentionHours > maxRunRetentionHours {
			t.Fatalf("RunRetentionHours out of bounds: %d", cfg.RunRetentionHours)
		}
	})
}
