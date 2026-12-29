// Package config parses and validates subagent-guard JSON configuration files.
package config

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	// MaxConfigBytes caps configuration file and payload size at 1 MiB.
	MaxConfigBytes = 1 << 20

	DefaultMaxConcurrent     = 3
	DefaultMinAvailableMB    = 1024
	DefaultMaxOutputBytes    = 65536
	DefaultGracePeriodMS     = 3000
	DefaultMaxRetainedRuns   = 200
	DefaultRunRetentionHours = 168
	DefaultMaxHeapMB         = 512
	DefaultScoutMaxHeapMB    = 64
	DefaultScoutMaxTurns     = 16
	DefaultTimeoutS          = 300
	DefaultHookTimeoutS      = 30

	minConcurrent        = 1
	maxConcurrent        = 64
	minAvailableMB       = 64
	minOutputBytes       = 1024
	maxOutputBytes       = 16777216
	minGraceMS           = 50
	maxGraceMS           = 60000
	minMaxRetainedRuns   = 1
	maxMaxRetainedRuns   = 10000
	minRunRetentionHours = 1
	maxRunRetentionHours = 8760
	minHeapMB            = 64
	maxHeapMB            = 65536
	minTimeoutS          = 1
	maxTimeoutS          = 86400
	minHookTimeout       = 1
	maxHookTimeout       = 600
	minScoutMaxTurns     = 1
	maxScoutMaxTurns     = 64
)

var (
	roleNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	toolNameRE = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	envNameRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

	defaultScoutTools = []string{"read", "grep", "find", "ls"}
	validScoutTools   = map[string]bool{
		"read": true,
		"grep": true,
		"find": true,
		"ls":   true,
	}
	loopbackHosts = map[string]bool{
		"127.0.0.1": true,
		"localhost": true,
		"::1":       true,
	}

	validEfforts = map[string]bool{
		"":       true,
		"low":    true,
		"medium": true,
		"high":   true,
	}

	forbiddenSystemPrefixes = []string{
		"/proc", "/dev", "/sys", "/run", "/etc", "/boot",
		"/usr", "/bin", "/sbin", "/lib", "/lib64",
	}
	forbiddenExactPaths = map[string]bool{
		"/":      true,
		"/tmp":   true,
		"/var":   true,
		"/home":  true,
		"/Users": true,
		"/root":  true,
	}
)

// IsUnsafeWorkdirPath reports whether p is "/", under a forbidden system tree,
// or an exact shared/top-level directory that must never be mounted as a workdir.
func IsUnsafeWorkdirPath(p string) bool {
	clean := filepath.Clean(p)
	if forbiddenExactPaths[clean] {
		return true
	}
	for _, prefix := range forbiddenSystemPrefixes {
		rel, err := filepath.Rel(prefix, clean)
		if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
			return true
		}
	}
	return false
}

// Config defines supervisor limits, confinement, hooks, and worker roles.
type Config struct {
	MaxConcurrent     int
	MinAvailableMB    int
	MaxOutputBytes    int
	GracePeriodMS     int
	MaxRetainedRuns   int
	RunRetentionHours int
	StateDir          string
	CgroupMemoryMax   bool
	Sandbox           SandboxConfig
	Hooks             HooksConfig
	Roles             map[string]RoleConfig
}

// SandboxConfig defines fail-closed Bubblewrap confinement settings.
type SandboxConfig struct {
	Enabled             bool
	BwrapPath           string
	Fallback            string
	AllowNetwork        bool
	ReadOnlyBinds       []string
	AllowedWorkdirRoots []string
	EnvAllowlist        []string
	PiModelsPath        string
}

// HooksConfig defines generic operator-configured lifecycle hooks.
type HooksConfig struct {
	PreStart string
	PostExit string
	TimeoutS int
}

// RoleConfig defines one operator-approved worker role.
// Executables come strictly from configuration, never from caller prompts.
type RoleConfig struct {
	Backend      string
	Binary       string
	Command      []string
	Provider     string
	Model        string
	APIFamily    string
	BaseURL      string
	APIKeyEnv    string
	MaxTurns     int
	Effort       string
	Readonly     bool
	AllowNetwork *bool
	EnvAllowlist []string
	Tools        []string
	MaxHeapMB    int
	TimeoutS     int
}

// DefaultStateDir returns the per-user temporary state directory.
func DefaultStateDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("subagent-guard-%d", os.Getuid()))
}

// EffectiveStateDir returns StateDir when set, otherwise DefaultStateDir.
func (c Config) EffectiveStateDir() string {
	if c.StateDir != "" {
		return c.StateDir
	}
	return DefaultStateDir()
}

// ValidRoleName reports whether name matches the allowed role identifier grammar.
func ValidRoleName(name string) bool {
	return roleNameRE.MatchString(name)
}

type rawConfig struct {
	MaxConcurrent     jsontext.Value `json:"max_concurrent"`
	MinAvailableMB    jsontext.Value `json:"min_available_mb"`
	MaxOutputBytes    jsontext.Value `json:"max_output_bytes"`
	GracePeriodMS     jsontext.Value `json:"grace_period_ms"`
	MaxRetainedRuns   jsontext.Value `json:"max_retained_runs"`
	RunRetentionHours jsontext.Value `json:"run_retention_hours"`
	StateDir          jsontext.Value `json:"state_dir"`
	CgroupMemoryMax   jsontext.Value `json:"cgroup_memory_max"`
	Sandbox           jsontext.Value `json:"sandbox"`
	Hooks             jsontext.Value `json:"hooks"`
	Roles             jsontext.Value `json:"roles"`
}

type rawSandbox struct {
	Enabled             jsontext.Value `json:"enabled"`
	BwrapPath           jsontext.Value `json:"bwrap_path"`
	Fallback            jsontext.Value `json:"fallback"`
	AllowNetwork        jsontext.Value `json:"allow_network"`
	ReadOnlyBinds       jsontext.Value `json:"read_only_binds"`
	AllowedWorkdirRoots jsontext.Value `json:"allowed_workdir_roots"`
	EnvAllowlist        jsontext.Value `json:"env_allowlist"`
	PiModelsPath        jsontext.Value `json:"pi_models_path"`
}

type rawHooks struct {
	PreStart jsontext.Value `json:"pre_start"`
	PostExit jsontext.Value `json:"post_exit"`
	TimeoutS jsontext.Value `json:"timeout_s"`
}

type rawRole struct {
	Backend      jsontext.Value `json:"backend"`
	Binary       jsontext.Value `json:"binary"`
	Command      jsontext.Value `json:"command"`
	Provider     jsontext.Value `json:"provider"`
	Model        jsontext.Value `json:"model"`
	APIFamily    jsontext.Value `json:"api_family"`
	BaseURL      jsontext.Value `json:"base_url"`
	APIKeyEnv    jsontext.Value `json:"api_key_env"`
	MaxTurns     jsontext.Value `json:"max_turns"`
	Effort       jsontext.Value `json:"effort"`
	Readonly     jsontext.Value `json:"readonly"`
	AllowNetwork jsontext.Value `json:"allow_network"`
	EnvAllowlist jsontext.Value `json:"env_allowlist"`
	Tools        jsontext.Value `json:"tools"`
	MaxHeapMB    jsontext.Value `json:"max_heap_mb"`
	TimeoutS     jsontext.Value `json:"timeout_s"`
}

// LoadFile reads and validates a JSON configuration file up to MaxConfigBytes.
func LoadFile(path string) (cfg Config, err error) {
	if strings.TrimSpace(path) == "" {
		return Config{}, errors.New("config path is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open config: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close config: %w", cerr)
		}
	}()

	data, err := io.ReadAll(io.LimitReader(f, MaxConfigBytes+1))
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	if len(data) > MaxConfigBytes {
		return Config{}, fmt.Errorf("config exceeds maximum size of %d bytes", MaxConfigBytes)
	}
	return Parse(data)
}

// Parse strictly decodes and validates JSON configuration bytes.
func Parse(data []byte) (Config, error) {
	if len(data) > MaxConfigBytes {
		return Config{}, fmt.Errorf("config exceeds maximum size of %d bytes", MaxConfigBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Config{}, errors.New("config must be a JSON object")
	}

	var raw rawConfig
	if err := jsonv2.Unmarshal(data, &raw, jsonv2.RejectUnknownMembers(true)); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}

	maxConc, err := decodeIntDefault("max_concurrent", raw.MaxConcurrent, DefaultMaxConcurrent, minConcurrent, maxConcurrent)
	if err != nil {
		return Config{}, err
	}
	minAvail, err := decodeIntDefault("min_available_mb", raw.MinAvailableMB, DefaultMinAvailableMB, minAvailableMB, 0)
	if err != nil {
		return Config{}, err
	}
	maxOut, err := decodeIntDefault("max_output_bytes", raw.MaxOutputBytes, DefaultMaxOutputBytes, minOutputBytes, maxOutputBytes)
	if err != nil {
		return Config{}, err
	}
	graceMS, err := decodeIntDefault("grace_period_ms", raw.GracePeriodMS, DefaultGracePeriodMS, minGraceMS, maxGraceMS)
	if err != nil {
		return Config{}, err
	}
	maxRetained, err := decodeIntDefault("max_retained_runs", raw.MaxRetainedRuns, DefaultMaxRetainedRuns, minMaxRetainedRuns, maxMaxRetainedRuns)
	if err != nil {
		return Config{}, err
	}
	retentionHours, err := decodeIntDefault("run_retention_hours", raw.RunRetentionHours, DefaultRunRetentionHours, minRunRetentionHours, maxRunRetentionHours)
	if err != nil {
		return Config{}, err
	}
	stateDir, err := decodeStringOptional("state_dir", raw.StateDir)
	if err != nil {
		return Config{}, err
	}
	if stateDir != "" {
		if strings.TrimSpace(stateDir) == "" {
			return Config{}, errors.New("state_dir must not be whitespace only")
		}
		if strings.ContainsRune(stateDir, '\x00') {
			return Config{}, errors.New("state_dir must not contain NUL bytes")
		}
		stateDir = filepath.Clean(stateDir)
	}
	cgroupMax, err := decodeBoolOptional("cgroup_memory_max", raw.CgroupMemoryMax)
	if err != nil {
		return Config{}, err
	}
	sandboxCfg, err := decodeSandbox(raw.Sandbox)
	if err != nil {
		return Config{}, err
	}
	hooksCfg, err := decodeHooks(raw.Hooks)
	if err != nil {
		return Config{}, err
	}

	roles, err := decodeRoles(raw.Roles)
	if err != nil {
		return Config{}, err
	}

	return Config{
		MaxConcurrent:     maxConc,
		MinAvailableMB:    minAvail,
		MaxOutputBytes:    maxOut,
		GracePeriodMS:     graceMS,
		MaxRetainedRuns:   maxRetained,
		RunRetentionHours: retentionHours,
		StateDir:          stateDir,
		CgroupMemoryMax:   cgroupMax,
		Sandbox:           sandboxCfg,
		Hooks:             hooksCfg,
		Roles:             roles,
	}, nil
}

func decodeSandbox(raw jsontext.Value) (SandboxConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return SandboxConfig{Enabled: false, Fallback: "fail"}, nil
	}
	if isJSONNull(trimmed) {
		return SandboxConfig{}, errors.New("sandbox must not be null")
	}
	if trimmed[0] != '{' {
		return SandboxConfig{}, errors.New("sandbox must be a JSON object")
	}

	var rs rawSandbox
	if err := jsonv2.Unmarshal(trimmed, &rs, jsonv2.RejectUnknownMembers(true)); err != nil {
		return SandboxConfig{}, fmt.Errorf("decode sandbox: %w", err)
	}

	enabled := true
	if len(bytes.TrimSpace(rs.Enabled)) > 0 {
		var err error
		enabled, err = decodeBoolOptional("sandbox.enabled", rs.Enabled)
		if err != nil {
			return SandboxConfig{}, err
		}
	}

	bwrapPath, err := decodeStringOptional("sandbox.bwrap_path", rs.BwrapPath)
	if err != nil {
		return SandboxConfig{}, err
	}
	if bwrapPath != "" {
		bwrapPath, err = validateAbsPath("sandbox.bwrap_path", bwrapPath, false)
		if err != nil {
			return SandboxConfig{}, err
		}
	}

	fallback, err := decodeStringOptional("sandbox.fallback", rs.Fallback)
	if err != nil {
		return SandboxConfig{}, err
	}
	if fallback != "" && fallback != "fail" {
		return SandboxConfig{}, errors.New(`sandbox.fallback must be "fail"`)
	}
	if fallback == "" {
		fallback = "fail"
	}

	allowNet, err := decodeBoolOptional("sandbox.allow_network", rs.AllowNetwork)
	if err != nil {
		return SandboxConfig{}, err
	}

	roBinds, err := decodeStringSliceOptional("sandbox.read_only_binds", rs.ReadOnlyBinds)
	if err != nil {
		return SandboxConfig{}, err
	}
	for i, bind := range roBinds {
		cleaned, verr := validateAbsPath(fmt.Sprintf("sandbox.read_only_binds[%d]", i), bind, true)
		if verr != nil {
			return SandboxConfig{}, verr
		}
		roBinds[i] = cleaned
	}

	allowedRoots, err := decodeStringSliceOptional("sandbox.allowed_workdir_roots", rs.AllowedWorkdirRoots)
	if err != nil {
		return SandboxConfig{}, err
	}
	for i, root := range allowedRoots {
		field := fmt.Sprintf("sandbox.allowed_workdir_roots[%d]", i)
		cleaned, verr := validateAbsPath(field, root, true)
		if verr != nil {
			return SandboxConfig{}, verr
		}
		if IsUnsafeWorkdirPath(cleaned) {
			return SandboxConfig{}, fmt.Errorf("%s must not target system root %q", field, cleaned)
		}
		allowedRoots[i] = cleaned
	}

	envAllow, err := decodeEnvAllowlist("sandbox.env_allowlist", rs.EnvAllowlist)
	if err != nil {
		return SandboxConfig{}, err
	}

	piModelsPath, err := decodeStringOptional("sandbox.pi_models_path", rs.PiModelsPath)
	if err != nil {
		return SandboxConfig{}, err
	}
	if piModelsPath != "" {
		if strings.ContainsAny(piModelsPath, "\r\n") {
			return SandboxConfig{}, errors.New("sandbox.pi_models_path must not contain CR/LF")
		}
		piModelsPath, err = validateAbsPath("sandbox.pi_models_path", piModelsPath, true)
		if err != nil {
			return SandboxConfig{}, err
		}
	}

	return SandboxConfig{
		Enabled:             enabled,
		BwrapPath:           bwrapPath,
		Fallback:            fallback,
		AllowNetwork:        allowNet,
		ReadOnlyBinds:       roBinds,
		AllowedWorkdirRoots: allowedRoots,
		EnvAllowlist:        envAllow,
		PiModelsPath:        piModelsPath,
	}, nil
}

func decodeHooks(raw jsontext.Value) (HooksConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return HooksConfig{TimeoutS: DefaultHookTimeoutS}, nil
	}
	if isJSONNull(trimmed) {
		return HooksConfig{}, errors.New("hooks must not be null")
	}
	if trimmed[0] != '{' {
		return HooksConfig{}, errors.New("hooks must be a JSON object")
	}

	var rh rawHooks
	if err := jsonv2.Unmarshal(trimmed, &rh, jsonv2.RejectUnknownMembers(true)); err != nil {
		return HooksConfig{}, fmt.Errorf("decode hooks: %w", err)
	}

	preStart, err := decodeHookPath("hooks.pre_start", rh.PreStart)
	if err != nil {
		return HooksConfig{}, err
	}
	postExit, err := decodeHookPath("hooks.post_exit", rh.PostExit)
	if err != nil {
		return HooksConfig{}, err
	}
	timeoutS, err := decodeIntDefault("hooks.timeout_s", rh.TimeoutS, DefaultHookTimeoutS, minHookTimeout, maxHookTimeout)
	if err != nil {
		return HooksConfig{}, err
	}

	return HooksConfig{
		PreStart: preStart,
		PostExit: postExit,
		TimeoutS: timeoutS,
	}, nil
}

func decodeHookPath(field string, raw jsontext.Value) (string, error) {
	p, err := decodeStringOptional(field, raw)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", nil
	}
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("%s must not be whitespace only", field)
	}
	if strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("%s must not contain NUL bytes", field)
	}
	return filepath.Clean(p), nil
}

func validateAbsPath(field, p string, forbidRoot bool) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("%s must not be whitespace only", field)
	}
	if strings.ContainsRune(p, '\x00') {
		return "", fmt.Errorf("%s must not contain NUL bytes", field)
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s must be an absolute path", field)
	}
	cleaned := filepath.Clean(p)
	if forbidRoot && cleaned == "/" {
		return "", fmt.Errorf("%s must not be \"/\"", field)
	}
	return cleaned, nil
}

func decodeEnvAllowlist(field string, raw jsontext.Value) ([]string, error) {
	names, err := decodeStringSliceOptional(field, raw)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if !envNameRE.MatchString(name) {
			return nil, fmt.Errorf("%s contains invalid environment variable name %q", field, name)
		}
	}
	return names, nil
}

func decodeRoles(raw jsontext.Value) (map[string]RoleConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("roles is required")
	}
	if isJSONNull(trimmed) {
		return nil, errors.New("roles must not be null")
	}
	if trimmed[0] != '{' {
		return nil, errors.New("roles must be a JSON object")
	}

	var rawMap map[string]jsontext.Value
	if err := jsonv2.Unmarshal(trimmed, &rawMap, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("decode roles: %w", err)
	}
	if len(rawMap) == 0 {
		return nil, errors.New("roles must contain at least one role")
	}

	roles := make(map[string]RoleConfig, len(rawMap))
	for name, entry := range rawMap {
		if !roleNameRE.MatchString(name) {
			return nil, fmt.Errorf("invalid role name %q", name)
		}
		role, err := decodeRole(name, entry)
		if err != nil {
			return nil, err
		}
		roles[name] = role
	}
	return roles, nil
}

func decodeRole(name string, raw jsontext.Value) (RoleConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isJSONNull(trimmed) || trimmed[0] != '{' {
		return RoleConfig{}, fmt.Errorf("role %q must be a JSON object", name)
	}

	var rr rawRole
	if err := jsonv2.Unmarshal(trimmed, &rr, jsonv2.RejectUnknownMembers(true)); err != nil {
		return RoleConfig{}, fmt.Errorf("decode role %q: %w", name, err)
	}

	backend, err := decodeStringOptional("roles."+name+".backend", rr.Backend)
	if err != nil {
		return RoleConfig{}, err
	}
	if backend != "pi" && backend != "command" && backend != "scout" {
		return RoleConfig{}, fmt.Errorf("role %q backend must be \"pi\", \"command\", or \"scout\"", name)
	}

	binary, err := decodeStringOptional("roles."+name+".binary", rr.Binary)
	if err != nil {
		return RoleConfig{}, err
	}
	if binary != "" {
		if backend != "pi" {
			return RoleConfig{}, fmt.Errorf("role %q binary is only valid for backend \"pi\"", name)
		}
		if strings.ContainsAny(binary, "\r\n") {
			return RoleConfig{}, fmt.Errorf("role %q binary must not contain CR/LF", name)
		}
		binary, err = validateAbsPath("roles."+name+".binary", binary, true)
		if err != nil {
			return RoleConfig{}, err
		}
	}

	command, err := decodeStringSliceOptional("roles."+name+".command", rr.Command)
	if err != nil {
		return RoleConfig{}, err
	}
	switch backend {
	case "command":
		if len(command) == 0 {
			return RoleConfig{}, fmt.Errorf("role %q command is required for backend \"command\"", name)
		}
		if strings.TrimSpace(command[0]) == "" {
			return RoleConfig{}, fmt.Errorf("role %q command executable must not be empty", name)
		}
		for i, arg := range command {
			if strings.ContainsRune(arg, '\x00') {
				return RoleConfig{}, fmt.Errorf("role %q command[%d] must not contain NUL bytes", name, i)
			}
		}
	case "pi":
		if len(command) > 0 {
			return RoleConfig{}, fmt.Errorf("role %q command is forbidden for backend \"pi\"", name)
		}
	case "scout":
		if len(command) > 0 {
			return RoleConfig{}, fmt.Errorf("role %q command is forbidden for backend \"scout\"", name)
		}
	}

	provider, err := decodeStringOptional("roles."+name+".provider", rr.Provider)
	if err != nil {
		return RoleConfig{}, err
	}
	if strings.ContainsRune(provider, '\x00') {
		return RoleConfig{}, fmt.Errorf("role %q provider must not contain NUL bytes", name)
	}

	model, err := decodeStringOptional("roles."+name+".model", rr.Model)
	if err != nil {
		return RoleConfig{}, err
	}
	if strings.ContainsRune(model, '\x00') {
		return RoleConfig{}, fmt.Errorf("role %q model must not contain NUL bytes", name)
	}

	apiFamily, err := decodeStringOptional("roles."+name+".api_family", rr.APIFamily)
	if err != nil {
		return RoleConfig{}, err
	}
	baseURL, err := decodeStringOptional("roles."+name+".base_url", rr.BaseURL)
	if err != nil {
		return RoleConfig{}, err
	}
	apiKeyEnv, err := decodeStringOptional("roles."+name+".api_key_env", rr.APIKeyEnv)
	if err != nil {
		return RoleConfig{}, err
	}

	effort, err := decodeStringOptional("roles."+name+".effort", rr.Effort)
	if err != nil {
		return RoleConfig{}, err
	}
	if !validEfforts[effort] {
		return RoleConfig{}, fmt.Errorf("role %q effort must be \"\", \"low\", \"medium\", or \"high\"", name)
	}

	readonly := false
	if backend == "scout" {
		if len(bytes.TrimSpace(rr.Readonly)) == 0 {
			readonly = true
		} else {
			readonly, err = decodeBoolOptional("roles."+name+".readonly", rr.Readonly)
			if err != nil {
				return RoleConfig{}, err
			}
			if !readonly {
				return RoleConfig{}, fmt.Errorf("role %q readonly must be true for backend \"scout\"", name)
			}
		}
	} else {
		readonly, err = decodeBoolOptional("roles."+name+".readonly", rr.Readonly)
		if err != nil {
			return RoleConfig{}, err
		}
	}

	allowNetwork, err := decodeBoolPtrOptional("roles."+name+".allow_network", rr.AllowNetwork)
	if err != nil {
		return RoleConfig{}, err
	}

	envAllowlist, err := decodeEnvAllowlist("roles."+name+".env_allowlist", rr.EnvAllowlist)
	if err != nil {
		return RoleConfig{}, err
	}

	tools, err := decodeStringSliceOptional("roles."+name+".tools", rr.Tools)
	if err != nil {
		return RoleConfig{}, err
	}
	for _, tool := range tools {
		if !toolNameRE.MatchString(tool) {
			return RoleConfig{}, fmt.Errorf("role %q has invalid tool name %q", name, tool)
		}
	}

	defaultHeap := DefaultMaxHeapMB
	defaultTurns := 0
	var maxTurns int
	if backend == "scout" {
		defaultHeap = DefaultScoutMaxHeapMB
		defaultTurns = DefaultScoutMaxTurns
		if apiFamily == "" {
			switch provider {
			case "openai":
				apiFamily = "openai"
			case "anthropic":
				apiFamily = "anthropic"
			default:
				return RoleConfig{}, fmt.Errorf("role %q api_family is required for backend \"scout\"", name)
			}
		}
		if apiFamily != "openai" && apiFamily != "anthropic" {
			return RoleConfig{}, fmt.Errorf("role %q api_family must be \"openai\" or \"anthropic\"", name)
		}
		if strings.TrimSpace(model) == "" || strings.ContainsAny(model, "\x00\r\n") {
			return RoleConfig{}, fmt.Errorf("role %q model is required for backend \"scout\" and must not contain CR/LF/NUL", name)
		}
		baseURL, err = validateScoutBaseURL("roles."+name+".base_url", baseURL)
		if err != nil {
			return RoleConfig{}, err
		}
		if apiKeyEnv != "" && !envNameRE.MatchString(apiKeyEnv) {
			return RoleConfig{}, fmt.Errorf("role %q api_key_env contains invalid environment variable name %q", name, apiKeyEnv)
		}
		if len(tools) == 0 {
			tools = slices.Clone(defaultScoutTools)
		} else {
			for _, tool := range tools {
				if !validScoutTools[tool] {
					return RoleConfig{}, fmt.Errorf("role %q tool %q is forbidden for backend \"scout\"", name, tool)
				}
			}
		}
		maxTurns, err = decodeIntDefault("roles."+name+".max_turns", rr.MaxTurns, defaultTurns, minScoutMaxTurns, maxScoutMaxTurns)
		if err != nil {
			return RoleConfig{}, err
		}
	} else {
		if apiFamily != "" {
			return RoleConfig{}, fmt.Errorf("role %q api_family is only valid for backend \"scout\"", name)
		}
		if baseURL != "" {
			return RoleConfig{}, fmt.Errorf("role %q base_url is only valid for backend \"scout\"", name)
		}
		if apiKeyEnv != "" {
			return RoleConfig{}, fmt.Errorf("role %q api_key_env is only valid for backend \"scout\"", name)
		}
		if len(bytes.TrimSpace(rr.MaxTurns)) > 0 {
			return RoleConfig{}, fmt.Errorf("role %q max_turns is only valid for backend \"scout\"", name)
		}
	}

	heap, err := decodeIntDefault("roles."+name+".max_heap_mb", rr.MaxHeapMB, defaultHeap, minHeapMB, maxHeapMB)
	if err != nil {
		return RoleConfig{}, err
	}
	timeout, err := decodeIntDefault("roles."+name+".timeout_s", rr.TimeoutS, DefaultTimeoutS, minTimeoutS, maxTimeoutS)
	if err != nil {
		return RoleConfig{}, err
	}

	return RoleConfig{
		Backend:      backend,
		Binary:       binary,
		Command:      command,
		Provider:     provider,
		Model:        model,
		APIFamily:    apiFamily,
		BaseURL:      baseURL,
		APIKeyEnv:    apiKeyEnv,
		MaxTurns:     maxTurns,
		Effort:       effort,
		Readonly:     readonly,
		AllowNetwork: allowNetwork,
		EnvAllowlist: envAllowlist,
		Tools:        tools,
		MaxHeapMB:    heap,
		TimeoutS:     timeout,
	}, nil
}

func validateScoutBaseURL(field, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s is required for backend \"scout\"", field)
	}
	if strings.ContainsAny(raw, " \t\r\n\x00") {
		return "", fmt.Errorf("%s must not contain whitespace or NUL bytes", field)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not contain embedded userinfo", field)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("%s must include a host", field)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !loopbackHosts[host] {
			return "", fmt.Errorf("%s must use https for non-loopback host %q", field, host)
		}
	default:
		return "", fmt.Errorf("%s scheme must be https (or http for loopback)", field)
	}
	return strings.TrimRight(raw, "/"), nil
}

func isJSONNull(trimmed []byte) bool {
	return bytes.Equal(trimmed, []byte("null"))
}

func decodeIntDefault(field string, raw jsontext.Value, def, minVal, maxVal int) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return def, nil
	}
	if isJSONNull(trimmed) {
		return 0, fmt.Errorf("%s must not be null", field)
	}
	var v int
	if err := jsonv2.Unmarshal(trimmed, &v); err != nil {
		return 0, fmt.Errorf("invalid %s: %w", field, err)
	}
	if v < 0 {
		return 0, fmt.Errorf("%s must not be negative", field)
	}
	if v == 0 {
		return def, nil
	}
	if v < minVal {
		return 0, fmt.Errorf("%s must be >= %d", field, minVal)
	}
	if maxVal > 0 && v > maxVal {
		return 0, fmt.Errorf("%s must be <= %d", field, maxVal)
	}
	return v, nil
}

func decodeStringOptional(field string, raw jsontext.Value) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}
	if isJSONNull(trimmed) {
		return "", fmt.Errorf("%s must not be null", field)
	}
	var v string
	if err := jsonv2.Unmarshal(trimmed, &v); err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	return v, nil
}

func decodeBoolOptional(field string, raw jsontext.Value) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, nil
	}
	if isJSONNull(trimmed) {
		return false, fmt.Errorf("%s must not be null", field)
	}
	var v bool
	if err := jsonv2.Unmarshal(trimmed, &v); err != nil {
		return false, fmt.Errorf("invalid %s: %w", field, err)
	}
	return v, nil
}

func decodeBoolPtrOptional(field string, raw jsontext.Value) (*bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if isJSONNull(trimmed) {
		return nil, fmt.Errorf("%s must not be null", field)
	}
	var v bool
	if err := jsonv2.Unmarshal(trimmed, &v); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", field, err)
	}
	return &v, nil
}

func decodeStringSliceOptional(field string, raw jsontext.Value) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if isJSONNull(trimmed) {
		return nil, fmt.Errorf("%s must not be null", field)
	}
	var rawElems []jsontext.Value
	if err := jsonv2.Unmarshal(trimmed, &rawElems); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", field, err)
	}
	out := make([]string, 0, len(rawElems))
	for i, elem := range rawElems {
		et := bytes.TrimSpace(elem)
		if isJSONNull(et) {
			return nil, fmt.Errorf("%s[%d] must not be null", field, i)
		}
		var s string
		if err := jsonv2.Unmarshal(et, &s); err != nil {
			return nil, fmt.Errorf("invalid %s[%d]: %w", field, i, err)
		}
		out = append(out, s)
	}
	return out, nil
}
