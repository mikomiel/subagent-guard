package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/hooks"
	"github.com/mikomiel/subagent-guard/internal/memguard"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
	"github.com/mikomiel/subagent-guard/internal/sandbox"
	"github.com/mikomiel/subagent-guard/internal/scout"
)

const (
	StateRunning   = "running"
	StateCompleted = "completed"
	StateFailed    = "failed"
	StateStopped   = "stopped"
	StateUnproven  = "unproven"

	maxStderrBytes          = 64 << 10
	maxMetaBytes            = 1 << 20
	maxSessionBytes         = 64 << 20
	maxHeldMarkerBytes      = 64 << 10
	maxInMemoryFinishedRuns = 64
)

var (
	// ErrMaxConcurrent indicates all configured worker slots are occupied.
	ErrMaxConcurrent = errors.New("max concurrent workers reached")
	// ErrRunNotFound indicates no active or persisted run matches the ID.
	ErrRunNotFound = errors.New("run not found")
	// ErrRunNotResumable indicates a prior run is running or lacks proven exit.
	ErrRunNotResumable = errors.New("run is not resumable")
	// ErrRunNotLive indicates metadata says running but no live supervisor tracks it.
	ErrRunNotLive = errors.New("run has no live supervisor process")

	runIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// LaunchSpec describes a prepared worker command before optional wrapping.
type LaunchSpec struct {
	RunID       string
	RoleName    string
	Role        config.RoleConfig
	Workdir     string
	RunDir      string
	SessionPath string
	Argv        []string
	Env         []string
	Readonly    bool
}

// WrapCommandFunc wraps a worker launch (for confinement, locking, or hooks).
// The returned cleanup callback always runs after the worker exits.
type WrapCommandFunc func(ctx context.Context, spec LaunchSpec) (LaunchSpec, func() error, error)

// Options configures a Manager.
type Options struct {
	Config         config.Config
	Guard          *memguard.Guard
	SandboxPlanner *sandbox.Planner
	WrapCommand    WrapCommandFunc
	EnvPassthrough []string
	BaseEnv        map[string]string
	MaxSpillBytes  int64
	Now            func() time.Time
}

// SandboxDiag records confinement settings applied to one run.
type SandboxDiag struct {
	Enabled      bool   `json:"enabled"`
	Confinement  string `json:"confinement"`
	Readonly     bool   `json:"readonly"`
	AllowNetwork bool   `json:"allow_network"`
}

// HookDiag records lifecycle hook outcomes for one run.
type HookDiag struct {
	PreStart     string `json:"pre_start"`
	PostExit     string `json:"post_exit"`
	TeardownHeld bool   `json:"teardown_held"`
}

// SpawnRequest starts a new background or synchronous worker run.
type SpawnRequest struct {
	Role       string
	Workdir    string
	Prompt     string
	WaitMemory bool
}

// ContinueRequest starts a new run seeded with a prior run's session.jsonl.
type ContinueRequest struct {
	ParentRunID string
	Prompt      string
	Workdir     string
	WaitMemory  bool
}

// JobSnapshot is the JSON-serializable state of one worker run.
type JobSnapshot struct {
	RunID               string              `json:"run_id"`
	ParentRunID         string              `json:"parent_run_id,omitempty"`
	Role                string              `json:"role"`
	Backend             string              `json:"backend"`
	Workdir             string              `json:"workdir"`
	State               string              `json:"state"`
	ExitCode            int                 `json:"exit_code"`
	ExitState           procgroup.ExitState `json:"exit_state"`
	Stopped             bool                `json:"stopped"`
	Error               string              `json:"error,omitempty"`
	SessionPath         string              `json:"session_path"`
	OutputPath          string              `json:"output_path"`
	StderrPath          string              `json:"stderr_path"`
	StartedAt           time.Time           `json:"started_at"`
	FinishedAt          *time.Time          `json:"finished_at,omitempty"`
	Turns               int                 `json:"turns"`
	LastTool            string              `json:"last_tool"`
	Usage               Usage               `json:"usage"`
	FinalReply          string              `json:"final_reply"`
	ReplyTruncated      bool                `json:"reply_truncated"`
	AssistantStopReason string              `json:"assistant_stop_reason,omitempty"`
	AssistantError      string              `json:"assistant_error,omitempty"`
	Lines               int64               `json:"lines"`
	Bytes               int64               `json:"bytes"`
	MalformedLines      int64               `json:"malformed_lines"`
	OversizedLines      int64               `json:"oversized_lines"`
	SpillBytes          int64               `json:"spill_bytes"`
	SpillTruncated      bool                `json:"spill_truncated"`
	GitRepo             bool                `json:"git_repo"`
	ChangedPaths        []string            `json:"changed_paths"`
	DiffStat            string              `json:"diff_stat"`
	ObservationError    string              `json:"observation_error,omitzero"`
	Sandbox             SandboxDiag         `json:"sandbox"`
	Hooks               HookDiag            `json:"hooks"`
	AvailableMB         int                 `json:"available_mb"`
	ReservedMB          int                 `json:"reserved_mb"`
}

func (s *JobSnapshot) normalize() {
	if s.ChangedPaths == nil {
		s.ChangedPaths = []string{}
	} else {
		for i, p := range s.ChangedPaths {
			s.ChangedPaths[i] = sanitizeUTF8(p)
		}
	}
	s.LastTool = sanitizeUTF8(s.LastTool)
	s.FinalReply = sanitizeUTF8(s.FinalReply)
	s.AssistantStopReason = sanitizeUTF8(s.AssistantStopReason)
	s.AssistantError = sanitizeUTF8(s.AssistantError)
	s.Error = sanitizeUTF8(s.Error)
	s.DiffStat = sanitizeUTF8(s.DiffStat)
	s.ObservationError = sanitizeUTF8(s.ObservationError)
}

// BuildPiArgv builds the isolated Pi headless JSON argv for a configured role.
func BuildPiArgv(role config.RoleConfig, sessionPath, prompt string) []string {
	bin := "pi"
	if role.Binary != "" {
		bin = role.Binary
	}
	argv := []string{
		bin,
		"--mode", "json",
		"-p",
		"--no-extensions",
		"--no-mcp",
		"--no-skills",
		"--no-prompt-templates",
		"--no-context-files",
		"--no-approve",
	}
	if role.Provider != "" {
		argv = append(argv, "--provider", role.Provider)
	}
	if role.Model != "" {
		argv = append(argv, "--model", role.Model)
	}
	if role.Effort != "" {
		argv = append(argv, "--thinking", role.Effort)
	}
	if len(role.Tools) > 0 {
		argv = append(argv, "--tools", strings.Join(role.Tools, ","))
	}
	if sessionPath != "" {
		argv = append(argv, "--session", sessionPath)
	}
	if strings.HasPrefix(prompt, "-") {
		argv = append(argv, "--", prompt)
	} else {
		argv = append(argv, prompt)
	}
	return argv
}

type managedRun struct {
	mu            sync.Mutex
	snap          JobSnapshot
	persistErr    error
	reducer       *StreamReducer
	cancel        context.CancelFunc
	stopRequested atomic.Bool
	done          chan struct{}
	active        bool
}

// Manager supervises concurrent worker runs with memory and slot bounds.
type Manager struct {
	cfg        config.Config
	stateDir   string
	guard      *memguard.Guard
	planner    *sandbox.Planner
	locker     *sandbox.WriterLocker
	hookRunner *hooks.Runner
	opts       Options
	now        func() time.Time

	mu              sync.Mutex
	pruneMu         sync.RWMutex
	runs            map[string]*managedRun
	pendingSlots    int
	pendingReserved int
	wg              sync.WaitGroup
}

// NewManager creates a Manager backed by opts.Config's effective state directory.
func NewManager(opts Options) (*Manager, error) {
	cfg := opts.Config
	if len(cfg.Roles) == 0 {
		return nil, errors.New("config has no roles")
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = config.DefaultMaxConcurrent
	}
	if cfg.MinAvailableMB <= 0 {
		cfg.MinAvailableMB = config.DefaultMinAvailableMB
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = config.DefaultMaxOutputBytes
	}
	if cfg.GracePeriodMS <= 0 {
		cfg.GracePeriodMS = config.DefaultGracePeriodMS
	}
	if cfg.MaxRetainedRuns <= 0 {
		cfg.MaxRetainedRuns = config.DefaultMaxRetainedRuns
	}
	if cfg.RunRetentionHours <= 0 {
		cfg.RunRetentionHours = config.DefaultRunRetentionHours
	}
	if cfg.Hooks.TimeoutS <= 0 {
		cfg.Hooks.TimeoutS = config.DefaultHookTimeoutS
	}
	if opts.MaxSpillBytes <= 0 {
		opts.MaxSpillBytes = DefaultMaxSpillBytes
	}
	guard := opts.Guard
	if guard == nil {
		guard = &memguard.Guard{MinAvailableMB: cfg.MinAvailableMB}
	}
	planner := opts.SandboxPlanner
	if planner == nil {
		planner = &sandbox.Planner{}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	stateDir := cfg.EffectiveStateDir()
	if strings.TrimSpace(stateDir) == "" || strings.ContainsRune(stateDir, '\x00') || !filepath.IsAbs(stateDir) || filepath.Clean(stateDir) == "/" {
		return nil, fmt.Errorf("state_dir %q must be an absolute non-root path", stateDir)
	}
	stateDir = filepath.Clean(stateDir)
	grace := time.Duration(cfg.GracePeriodMS) * time.Millisecond
	return &Manager{
		cfg:        cfg,
		stateDir:   stateDir,
		guard:      guard,
		planner:    planner,
		locker:     sandbox.NewWriterLocker(),
		hookRunner: &hooks.Runner{Config: cfg.Hooks, Grace: grace},
		opts:       opts,
		now:        now,
		runs:       make(map[string]*managedRun),
	}, nil
}

// Spawn admits and starts a new background worker run.
func (m *Manager) Spawn(ctx context.Context, req SpawnRequest) (JobSnapshot, error) {
	_, snap, err := m.spawnInternal(ctx, req, "", "")
	return snap, err
}

// RunSync starts a worker run and blocks until it exits or ctx is cancelled.
func (m *Manager) RunSync(ctx context.Context, req SpawnRequest) (JobSnapshot, error) {
	mr, snap, err := m.spawnInternal(ctx, req, "", "")
	if err != nil {
		return snap, err
	}
	return waitOrStopManaged(ctx, mr)
}

func waitOrStopManaged(ctx context.Context, mr *managedRun) (JobSnapshot, error) {
	select {
	case <-mr.done:
		return mr.snapshot(), mr.persistFailure()
	default:
	}
	select {
	case <-mr.done:
		return mr.snapshot(), mr.persistFailure()
	case <-ctx.Done():
		waitErr := ctx.Err()
		mr.stopRequested.Store(true)
		mr.cancel()
		<-mr.done
		return mr.snapshot(), waitErr
	}
}

// Continue creates a fresh run seeded with a prior proven run's session.jsonl.
func (m *Manager) Continue(ctx context.Context, req ContinueRequest) (JobSnapshot, error) {
	_, snap, err := m.continueInternal(ctx, req)
	return snap, err
}

// ContinueSync starts a continuation run and blocks until it exits or ctx is cancelled.
func (m *Manager) ContinueSync(ctx context.Context, req ContinueRequest) (JobSnapshot, error) {
	mr, snap, err := m.continueInternal(ctx, req)
	if err != nil {
		return snap, err
	}
	return waitOrStopManaged(ctx, mr)
}

func (m *Manager) continueInternal(ctx context.Context, req ContinueRequest) (*managedRun, JobSnapshot, error) {
	if !runIDRE.MatchString(req.ParentRunID) {
		return nil, JobSnapshot{}, fmt.Errorf("%w: invalid run id %q", ErrRunNotFound, req.ParentRunID)
	}
	parent, err := m.loadResumableParent(req.ParentRunID)
	if err != nil {
		return nil, JobSnapshot{}, err
	}
	workdir := req.Workdir
	if strings.TrimSpace(workdir) == "" {
		workdir = parent.Workdir
	}
	return m.spawnInternal(
		ctx,
		SpawnRequest{
			Role:       parent.Role,
			Workdir:    workdir,
			Prompt:     req.Prompt,
			WaitMemory: req.WaitMemory,
		},
		parent.RunID,
		parent.SessionPath,
	)
}

func (m *Manager) loadResumableParent(parentRunID string) (JobSnapshot, error) {
	m.pruneMu.RLock()
	defer m.pruneMu.RUnlock()

	releaseLock, err := sandbox.AcquireRetentionReadLock(m.stateDir)
	if err != nil {
		return JobSnapshot{}, err
	}
	defer releaseLock()

	parent, err := m.Status(parentRunID)
	if err != nil {
		return JobSnapshot{}, err
	}
	if parent.State == StateRunning {
		return JobSnapshot{}, fmt.Errorf("%w: run %s is still running", ErrRunNotResumable, parent.RunID)
	}
	if parent.ExitState != procgroup.ExitProven {
		return JobSnapshot{}, fmt.Errorf("%w: run %s exit is %s", ErrRunNotResumable, parent.RunID, parent.ExitState)
	}
	return parent, nil
}

func (m *Manager) copyResumableParentSession(parentRunID, parentSession, dst string) error {
	m.pruneMu.RLock()
	defer m.pruneMu.RUnlock()

	releaseLock, err := sandbox.AcquireRetentionReadLock(m.stateDir)
	if err != nil {
		return err
	}
	defer releaseLock()

	return copyParentSession(m.stateDir, parentRunID, parentSession, dst)
}

func (m *Manager) spawnInternal(ctx context.Context, req SpawnRequest, parentRunID, parentSession string) (*managedRun, JobSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, JobSnapshot{}, err
	}
	role, ok := m.cfg.Roles[req.Role]
	if !ok {
		return nil, JobSnapshot{}, fmt.Errorf("unknown role %q", req.Role)
	}
	workdir, err := validateWorkdir(req.Workdir)
	if err != nil {
		return nil, JobSnapshot{}, err
	}
	if (role.Backend == "pi" || role.Backend == "scout") && strings.TrimSpace(req.Prompt) == "" {
		return nil, JobSnapshot{}, fmt.Errorf("prompt is required for %s backend", role.Backend)
	}
	if role.Backend == "scout" && !role.Readonly {
		return nil, JobSnapshot{}, errors.New("scout backend must be readonly")
	}

	availMB, err := m.reserveSlotAndMemory(ctx, role.MaxHeapMB, req.WaitMemory)
	if err != nil {
		return nil, JobSnapshot{}, err
	}
	pendingTransferred := false
	defer func() {
		if !pendingTransferred {
			m.releasePending(role.MaxHeapMB)
		}
	}()

	lockHandle, err := m.locker.Acquire(m.stateDir, workdir, role.Readonly)
	if err != nil {
		return nil, JobSnapshot{}, err
	}
	lockTransferred := false
	defer func() {
		if !lockTransferred {
			_ = lockHandle.Release()
		}
	}()

	runID, err := newRunID()
	if err != nil {
		return nil, JobSnapshot{}, err
	}
	runDir := filepath.Join(m.stateDir, "runs", runID)
	if err := sandbox.EnsurePrivateDir(m.stateDir); err != nil {
		return nil, JobSnapshot{}, err
	}
	if err := sandbox.EnsurePrivateDir(filepath.Join(m.stateDir, "runs")); err != nil {
		return nil, JobSnapshot{}, err
	}
	if err := os.Mkdir(runDir, 0o700); err != nil {
		return nil, JobSnapshot{}, fmt.Errorf("create run directory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(runDir)
		}
	}()
	tmpDir := filepath.Join(runDir, "tmp")
	if err := os.Mkdir(tmpDir, 0o700); err != nil {
		return nil, JobSnapshot{}, fmt.Errorf("create run tmp directory: %w", err)
	}
	childDir := filepath.Join(runDir, "child")
	if err := os.Mkdir(childDir, 0o700); err != nil {
		return nil, JobSnapshot{}, fmt.Errorf("create run child directory: %w", err)
	}

	sessionPath := filepath.Join(childDir, "session.jsonl")
	if parentRunID != "" {
		if err := m.copyResumableParentSession(parentRunID, parentSession, sessionPath); err != nil {
			return nil, JobSnapshot{}, err
		}
	}

	piModelsPath := ""
	if m.cfg.Sandbox.Enabled && role.Backend == "pi" {
		piModelsPath = m.cfg.Sandbox.PiModelsPath
	}
	stageDir, stageCleanup, err := sandbox.StageRoleConfigWithModels(runDir, req.Role, role, piModelsPath)
	if err != nil {
		return nil, JobSnapshot{}, err
	}
	stageTransferred := false
	defer func() {
		if !stageTransferred {
			_ = stageCleanup()
		}
	}()

	outputPath := filepath.Join(runDir, "output.ndjson")
	stderrPath := filepath.Join(runDir, "stderr.log")
	outFile, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, JobSnapshot{}, fmt.Errorf("create output log: %w", err)
	}
	errFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		_ = outFile.Close()
		return nil, JobSnapshot{}, fmt.Errorf("create stderr log: %w", err)
	}

	var (
		argv        []string
		spec        LaunchSpec
		sandboxDiag SandboxDiag
		cleanup     func() error
		scoutReq    *scout.Request
	)
	if role.Backend == "scout" {
		canonWork, perr := m.planner.ValidateWorkdir(workdir, m.stateDir, stageDir, childDir, m.cfg.Sandbox.AllowedWorkdirRoots)
		if perr != nil {
			_ = outFile.Close()
			_ = errFile.Close()
			return nil, JobSnapshot{}, perr
		}
		effectiveAllowNet := m.cfg.Sandbox.AllowNetwork
		if role.AllowNetwork != nil {
			effectiveAllowNet = *role.AllowNetwork
		}
		if (role.AllowNetwork != nil && !*role.AllowNetwork) || (m.cfg.Sandbox.Enabled && !effectiveAllowNet) {
			_ = outFile.Close()
			_ = errFile.Close()
			return nil, JobSnapshot{}, fmt.Errorf("scout backend requires network access (allow_network=false for role %q)", req.Role)
		}
		apiKey, kerr := m.resolveScoutAPIKey(role.APIKeyEnv)
		if kerr != nil {
			_ = outFile.Close()
			_ = errFile.Close()
			return nil, JobSnapshot{}, kerr
		}
		spec = LaunchSpec{
			RunID:       runID,
			RoleName:    req.Role,
			Role:        role,
			Workdir:     canonWork,
			RunDir:      runDir,
			SessionPath: sessionPath,
			Readonly:    true,
		}
		sandboxDiag = SandboxDiag{
			Enabled:      true,
			Confinement:  "os.Root",
			Readonly:     true,
			AllowNetwork: true,
		}
		scoutReq = &scout.Request{
			Role:        role,
			Workdir:     canonWork,
			Prompt:      req.Prompt,
			SessionPath: sessionPath,
			APIKey:      apiKey,
		}
	} else {
		if role.Backend == "pi" {
			argv = BuildPiArgv(role, sessionPath, req.Prompt)
		} else {
			argv = slices.Clone(role.Command)
		}

		spec = LaunchSpec{
			RunID:       runID,
			RoleName:    req.Role,
			Role:        role,
			Workdir:     workdir,
			RunDir:      runDir,
			SessionPath: sessionPath,
			Argv:        argv,
			Env:         m.buildEnv(tmpDir, role),
			Readonly:    role.Readonly,
		}

		sandboxDiag = SandboxDiag{
			Enabled:     m.cfg.Sandbox.Enabled,
			Confinement: "none",
			Readonly:    role.Readonly,
		}
		if m.cfg.Sandbox.Enabled {
			plan, perr := m.planner.Plan(sandbox.PlanRequest{
				Sandbox:    m.cfg.Sandbox,
				Role:       role,
				Workdir:    workdir,
				StateDir:   m.stateDir,
				RunDir:     runDir,
				StageDir:   stageDir,
				ChildDir:   childDir,
				WorkerArgv: spec.Argv,
				HostEnv:    m.buildHostEnvForSandbox(),
			})
			if perr != nil {
				_ = outFile.Close()
				_ = errFile.Close()
				return nil, JobSnapshot{}, perr
			}
			spec.Argv = plan.Argv
			spec.Env = plan.Env
			spec.Workdir = plan.Workdir
			sandboxDiag = SandboxDiag{
				Enabled:      true,
				Confinement:  "bwrap",
				Readonly:     role.Readonly,
				AllowNetwork: plan.AllowNetwork,
			}
		}

		// Apply systemd-run cgroup MemoryMax strictly outside Bubblewrap.
		// systemd-run --user --scope executes bwrap directly in the caller's process
		// (systemd-run(1)), so bwrap inherits the filtered spec.Env rather than the
		// systemd user manager's environment.
		if m.cfg.CgroupMemoryMax {
			spec.Argv = memguard.WrapCgroupMemoryMax(spec.Argv, role.MaxHeapMB)
		}

		if m.opts.WrapCommand != nil {
			spec, cleanup, err = m.opts.WrapCommand(ctx, spec)
			if err != nil {
				if cleanup != nil {
					_ = cleanup()
				}
				_ = outFile.Close()
				_ = errFile.Close()
				return nil, JobSnapshot{}, fmt.Errorf("wrap command: %w", err)
			}
		}
		if len(spec.Argv) == 0 || strings.TrimSpace(spec.Argv[0]) == "" {
			if cleanup != nil {
				_ = cleanup()
			}
			_ = outFile.Close()
			_ = errFile.Close()
			return nil, JobSnapshot{}, errors.New("wrapped command argv is empty")
		}
	}

	preStartStatus, preStartErr := m.hookRunner.RunPreStart(ctx, hooks.PreStartEvent{
		RunID:    runID,
		Role:     req.Role,
		Backend:  role.Backend,
		Workdir:  spec.Workdir,
		Readonly: role.Readonly,
		Tools:    slices.Clone(role.Tools),
	})
	if preStartErr != nil {
		if cleanup != nil {
			_ = cleanup()
		}
		_ = outFile.Close()
		_ = errFile.Close()
		return nil, JobSnapshot{}, preStartErr
	}

	baseline := ObserveWorkspace(ctx, spec.Workdir)
	reducer := NewStreamReducer(ReducerOptions{
		MaxLineBytes:   DefaultMaxLineBytes,
		MaxOutputBytes: m.cfg.MaxOutputBytes,
		Spill:          outFile,
		MaxSpillBytes:  m.opts.MaxSpillBytes,
	})
	stderrWriter := &cappedFileWriter{file: errFile, max: maxStderrBytes}

	startedAt := m.now().UTC()
	snap := JobSnapshot{
		RunID:            runID,
		ParentRunID:      parentRunID,
		Role:             req.Role,
		Backend:          role.Backend,
		Workdir:          spec.Workdir,
		State:            StateRunning,
		ExitCode:         -1,
		ExitState:        procgroup.ExitUnproven,
		SessionPath:      sessionPath,
		OutputPath:       outputPath,
		StderrPath:       stderrPath,
		StartedAt:        startedAt,
		GitRepo:          baseline.GitRepo,
		ChangedPaths:     []string{},
		ObservationError: baseline.ObservationError,
		Sandbox:          sandboxDiag,
		Hooks:            HookDiag{PreStart: preStartStatus, PostExit: hooks.StatusNone},
		AvailableMB:      availMB,
		ReservedMB:       role.MaxHeapMB,
	}

	if err := writeMetaAtomic(filepath.Join(runDir, "meta.json"), snap); err != nil {
		if cleanup != nil {
			_ = cleanup()
		}
		_ = outFile.Close()
		_ = errFile.Close()
		return nil, JobSnapshot{}, err
	}

	runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(role.TimeoutS)*time.Second)
	mr := &managedRun{
		snap:    snap,
		reducer: reducer,
		cancel:  cancel,
		done:    make(chan struct{}),
		active:  true,
	}

	m.mu.Lock()
	m.pendingSlots--
	m.pendingReserved -= role.MaxHeapMB
	pendingTransferred = true
	lockTransferred = true
	stageTransferred = true
	committed = true
	m.runs[runID] = mr
	m.wg.Add(1)
	m.mu.Unlock()

	if scoutReq != nil {
		scoutReq.EventWriter = reducer
	}
	grace := time.Duration(m.cfg.GracePeriodMS) * time.Millisecond
	go m.execute(runCtx, mr, spec, scoutReq, baseline, outFile, errFile, stderrWriter, lockHandle, stageCleanup, cleanup, grace)
	return mr, mr.snapshot(), nil
}

func (m *Manager) resolveScoutAPIKey(envName string) (string, error) {
	if envName == "" {
		return "", nil
	}
	if val, ok := m.opts.BaseEnv[envName]; ok {
		if strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("scout api_key_env %q is empty", envName)
		}
		return val, nil
	}
	val, ok := os.LookupEnv(envName)
	if !ok || strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("scout api_key_env %q is not set", envName)
	}
	return val, nil
}

func (m *Manager) execute(
	runCtx context.Context,
	mr *managedRun,
	spec LaunchSpec,
	scoutReq *scout.Request,
	baseline WorkspaceDiff,
	outFile *os.File,
	errFile *os.File,
	stderrWriter *cappedFileWriter,
	lockHandle *sandbox.LockHandle,
	stageCleanup func() error,
	cleanup func() error,
	grace time.Duration,
) {
	defer m.wg.Done()
	defer mr.cancel()
	defer close(mr.done)

	var (
		res       = procgroup.Result{ExitCode: -1, ExitState: procgroup.ExitUnproven}
		runErr    error
		cleanupEr error
		timedOut  bool
	)

	defer func() {
		mr.reducer.Finish()
		outCloseErr := outFile.Close()
		errCloseErr := errFile.Close()
		if cleanup != nil {
			if cerr := cleanup(); cerr != nil && cleanupEr == nil {
				cleanupEr = cerr
			}
		}

		after := ObserveWorkspace(context.Background(), spec.Workdir)
		diff := DiffWorkspace(baseline, after)
		sum := mr.reducer.Summary()
		finishedAt := m.now().UTC()

		var assistantErr error
		state := StateFailed
		if res.ExitState != procgroup.ExitProven {
			state = StateUnproven
		} else if res.Stopped {
			state = StateStopped
		} else if !timedOut && runErr == nil && res.ExitCode == 0 {
			if spec.Role.Backend == "pi" && (sum.AssistantStopReason == "error" || sum.AssistantStopReason == "aborted") {
				state = StateFailed
				assistantErr = fmt.Errorf("pi assistant message ended with stopReason=%s", sum.AssistantStopReason)
			} else {
				state = StateCompleted
			}
		}

		var (
			teardownHeld   bool
			postExitStatus = hooks.StatusNone
			lockErr        error
			stageErr       error
			postExitErr    error
		)
		if res.ExitState != procgroup.ExitProven {
			teardownHeld = true
			lockErr = lockHandle.Hold(spec.RunID)
			postExitStatus = hooks.StatusHeldUnprov
			if stageCleanup != nil {
				stageErr = stageCleanup()
			}
		} else {
			lockErr = lockHandle.Release()
			if stageCleanup != nil {
				stageErr = stageCleanup()
			}
			postExitStatus, postExitErr = m.hookRunner.RunPostExit(context.Background(), hooks.PostExitEvent{
				RunID:        spec.RunID,
				Role:         spec.RoleName,
				Backend:      spec.Role.Backend,
				Workdir:      spec.Workdir,
				Readonly:     spec.Role.Readonly,
				State:        state,
				ExitCode:     res.ExitCode,
				ExitState:    res.ExitState,
				Stopped:      res.Stopped,
				TeardownHeld: teardownHeld,
				ChangedPaths: diff.ChangedPaths,
				DiffStat:     diff.DiffStat,
			})
			if postExitErr != nil {
				teardownHeld = true
				state = StateFailed
			}
		}

		errText := ""
		for _, candidate := range []error{runErr, assistantErr, cleanupEr, outCloseErr, errCloseErr, lockErr, stageErr, postExitErr} {
			if candidate != nil {
				if errText != "" {
					errText += "; "
				}
				errText += candidate.Error()
			}
		}

		mr.mu.Lock()
		mr.snap.State = state
		mr.snap.ExitCode = res.ExitCode
		mr.snap.ExitState = res.ExitState
		mr.snap.Stopped = res.Stopped
		mr.snap.Error = sanitizeUTF8(errText)
		mr.snap.FinishedAt = &finishedAt
		applySummary(&mr.snap, sum)
		mr.snap.GitRepo = diff.GitRepo
		mr.snap.ChangedPaths = diff.ChangedPaths
		mr.snap.DiffStat = diff.DiffStat
		mr.snap.ObservationError = diff.ObservationError
		mr.snap.Hooks.PostExit = postExitStatus
		mr.snap.Hooks.TeardownHeld = teardownHeld
		mr.snap.normalize()
		finalSnap := mr.snap
		mr.mu.Unlock()

		metaErr := writeMetaAtomic(filepath.Join(spec.RunDir, "meta.json"), finalSnap)
		mr.mu.Lock()
		if postExitErr != nil {
			mr.persistErr = postExitErr
		}
		if lockErr != nil && res.ExitState != procgroup.ExitProven {
			if mr.persistErr != nil {
				mr.persistErr = fmt.Errorf("%w; hold writer lock: %v", mr.persistErr, lockErr)
			} else {
				mr.persistErr = fmt.Errorf("hold writer lock: %w", lockErr)
			}
		}
		if metaErr != nil {
			metaMsg := sanitizeUTF8("persist metadata: " + metaErr.Error())
			if mr.snap.Error != "" {
				mr.snap.Error += "; " + metaMsg
			} else {
				mr.snap.Error = metaMsg
			}
			if mr.persistErr != nil {
				mr.persistErr = fmt.Errorf("%w; persist metadata: %v", mr.persistErr, metaErr)
			} else {
				mr.persistErr = fmt.Errorf("persist metadata: %w", metaErr)
			}
		}
		mr.active = false
		mr.mu.Unlock()
		if metaErr == nil {
			m.mu.Lock()
			m.pruneInMemoryRunsLocked()
			m.mu.Unlock()
			m.pruneDiskRuns()
		}
	}()

	if scoutReq != nil {
		runErr = scout.Run(runCtx, *scoutReq)
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		stopRequested := mr.stopRequested.Load()
		switch {
		case timedOut:
			res = procgroup.Result{ExitCode: -1, ExitState: procgroup.ExitProven, Stopped: false}
			runErr = wrapTimeoutError(spec.Role.TimeoutS, runErr)
		case stopRequested && (runErr != nil || errors.Is(runCtx.Err(), context.Canceled)):
			res = procgroup.Result{ExitCode: -1, ExitState: procgroup.ExitProven, Stopped: true}
		case runErr != nil:
			res = procgroup.Result{ExitCode: -1, ExitState: procgroup.ExitProven}
		default:
			res = procgroup.Result{ExitCode: 0, ExitState: procgroup.ExitProven}
		}
		return
	}

	cmd := exec.CommandContext(runCtx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Workdir
	cmd.Env = spec.Env
	cmd.Stdin = nil
	cmd.Stdout = mr.reducer
	cmd.Stderr = stderrWriter
	res, runErr = procgroup.Run(cmd, grace)
	timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
	stopRequested := mr.stopRequested.Load()
	if timedOut {
		res.Stopped = false
		runErr = wrapTimeoutError(spec.Role.TimeoutS, runErr)
	} else {
		res.Stopped = stopRequested && (res.Stopped || runErr != nil)
	}
}

func wrapTimeoutError(timeoutS int, err error) error {
	switch {
	case err == nil:
		return fmt.Errorf("worker timed out after %ds: %w", timeoutS, context.DeadlineExceeded)
	case !errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("worker timed out after %ds (%w): %v", timeoutS, context.DeadlineExceeded, err)
	default:
		return fmt.Errorf("worker timed out after %ds: %w", timeoutS, err)
	}
}

func (m *Manager) pruneInMemoryRunsLocked() {
	limit := min(m.cfg.MaxRetainedRuns, maxInMemoryFinishedRuns)
	if limit <= 0 {
		return
	}
	type candidate struct {
		id string
		at time.Time
	}
	finished := make([]candidate, 0, len(m.runs))
	for id, mr := range m.runs {
		mr.mu.Lock()
		active := mr.active
		at := runSortTime(mr.snap)
		mr.mu.Unlock()
		if active {
			continue
		}
		finished = append(finished, candidate{id: id, at: at})
	}
	if len(finished) <= limit {
		return
	}
	slices.SortFunc(finished, func(a, b candidate) int {
		if cmp := a.at.Compare(b.at); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.id, b.id)
	})
	for i := range len(finished) - limit {
		delete(m.runs, finished[i].id)
	}
}

func (m *Manager) pruneDiskRuns() {
	m.pruneMu.Lock()
	defer m.pruneMu.Unlock()

	stateExists, err := sandbox.CheckExistingPrivateDir(m.stateDir)
	if err != nil || !stateExists {
		return
	}
	releaseLock, acquired, err := sandbox.TryAcquireRetentionWriteLock(m.stateDir)
	if err != nil || !acquired {
		return
	}
	defer releaseLock()

	protected, err := readHeldRunIDs(m.stateDir)
	if err != nil {
		return
	}
	m.mu.Lock()
	for id, mr := range m.runs {
		mr.mu.Lock()
		active := mr.active
		mr.mu.Unlock()
		if active {
			protected[id] = true
		}
	}
	m.mu.Unlock()

	runsDir := filepath.Join(m.stateDir, "runs")
	runsExists, err := sandbox.CheckExistingPrivateDir(runsDir)
	if err != nil || !runsExists {
		return
	}
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return
	}

	type diskCandidate struct {
		id   string
		path string
		at   time.Time
	}
	candidates := make([]diskCandidate, 0, len(entries))
	for _, entry := range entries {
		id := entry.Name()
		if !runIDRE.MatchString(id) || protected[id] {
			continue
		}
		runPath := filepath.Join(runsDir, id)
		info, lerr := os.Lstat(runPath)
		if lerr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		snap, loadErr := m.loadMeta(id)
		if loadErr != nil {
			continue
		}
		if snap.State == StateRunning || snap.ExitState != procgroup.ExitProven || snap.Hooks.TeardownHeld {
			continue
		}
		candidates = append(candidates, diskCandidate{
			id:   id,
			path: runPath,
			at:   runSortTime(snap),
		})
	}
	if len(candidates) == 0 {
		return
	}

	slices.SortFunc(candidates, func(a, b diskCandidate) int {
		if cmp := a.at.Compare(b.at); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.id, b.id)
	})

	cutoff := m.now().UTC().Add(-time.Duration(m.cfg.RunRetentionHours) * time.Hour)
	remaining := len(candidates)
	for _, cand := range candidates {
		expired := cand.at.Before(cutoff)
		excess := remaining > m.cfg.MaxRetainedRuns
		if !expired && !excess {
			break
		}
		if info, lerr := os.Lstat(cand.path); lerr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if err := os.RemoveAll(cand.path); err == nil {
			remaining--
			m.mu.Lock()
			if mr, ok := m.runs[cand.id]; ok {
				mr.mu.Lock()
				active := mr.active
				mr.mu.Unlock()
				if !active {
					delete(m.runs, cand.id)
				}
			}
			m.mu.Unlock()
		}
	}
}

func readHeldRunIDs(stateDir string) (map[string]bool, error) {
	locksDir := filepath.Join(stateDir, "locks")
	locksExists, err := sandbox.CheckExistingPrivateDir(locksDir)
	if err != nil {
		return nil, err
	}
	if !locksExists {
		return map[string]bool{}, nil
	}
	entries, err := os.ReadDir(locksDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]bool{}, nil
		}
		return nil, err
	}
	protected := make(map[string]bool)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".held.json") {
			continue
		}
		markerPath := filepath.Join(locksDir, entry.Name())
		info, lerr := os.Lstat(markerPath)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			return nil, lerr
		}
		if !info.Mode().IsRegular() || info.Size() > maxHeldMarkerBytes {
			continue
		}
		raw, rerr := readRegularBounded(markerPath, maxHeldMarkerBytes)
		if rerr != nil {
			if errors.Is(rerr, os.ErrNotExist) {
				continue
			}
			return nil, rerr
		}
		var marker struct {
			RunID string `json:"run_id"`
		}
		if jsonv2.Unmarshal(raw, &marker) == nil && runIDRE.MatchString(marker.RunID) {
			protected[marker.RunID] = true
		}
	}
	return protected, nil
}

func readRegularBounded(path string, maxBytes int64) (data []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	data, err = io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}

func runSortTime(snap JobSnapshot) time.Time {
	if snap.FinishedAt != nil {
		return snap.FinishedAt.UTC()
	}
	return snap.StartedAt.UTC()
}

func (m *Manager) reserveSlotAndMemory(ctx context.Context, reserveMB int, wait bool) (int, error) {
	m.mu.Lock()
	activeCount, activeReserved := m.activeUsageLocked()
	if activeCount+m.pendingSlots >= m.cfg.MaxConcurrent {
		m.mu.Unlock()
		return 0, ErrMaxConcurrent
	}
	m.pendingSlots++
	m.pendingReserved += reserveMB
	totalReserved := activeReserved + m.pendingReserved
	m.mu.Unlock()

	availMB, err := m.guard.Admit(ctx, totalReserved, wait)
	if err != nil {
		m.releasePending(reserveMB)
		return 0, err
	}
	return availMB, nil
}

func (m *Manager) releasePending(reserveMB int) {
	m.mu.Lock()
	m.pendingSlots--
	m.pendingReserved -= reserveMB
	m.mu.Unlock()
}

func (m *Manager) activeUsageLocked() (int, int) {
	count := 0
	reserved := 0
	for _, mr := range m.runs {
		mr.mu.Lock()
		if mr.active {
			count++
			reserved += mr.snap.ReservedMB
		}
		mr.mu.Unlock()
	}
	return count, reserved
}

func (m *Manager) buildEnv(tmpDir string, role config.RoleConfig) []string {
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/local/bin:/usr/bin:/bin"
	}
	homeEnv := os.Getenv("HOME")
	if homeEnv == "" {
		homeEnv = filepath.Dir(tmpDir)
	}
	base := map[string]string{
		"PATH":   pathEnv,
		"HOME":   homeEnv,
		"TMPDIR": tmpDir,
		"LANG":   "C.UTF-8",
	}
	for _, list := range [][]string{m.opts.EnvPassthrough, m.cfg.Sandbox.EnvAllowlist, role.EnvAllowlist} {
		for _, name := range list {
			if name == "" || strings.ContainsRune(name, '=') || name == "NODE_OPTIONS" {
				continue
			}
			if val, ok := os.LookupEnv(name); ok {
				base[name] = val
			}
		}
	}
	for k, v := range m.opts.BaseEnv {
		if k != "" && !strings.ContainsRune(k, '=') {
			base[k] = v
		}
	}

	keys := make([]string, 0, len(base))
	for k := range base {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	env := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		env = append(env, k+"="+base[k])
	}
	return memguard.ApplyNodeOptions(env, role.MaxHeapMB)
}

func (m *Manager) buildHostEnvForSandbox() []string {
	env := slices.Clone(os.Environ())
	for k, v := range m.opts.BaseEnv {
		if k != "" && !strings.ContainsRune(k, '=') {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Status returns the live or persisted snapshot for runID.
func (m *Manager) Status(runID string) (JobSnapshot, error) {
	if !runIDRE.MatchString(runID) {
		return JobSnapshot{}, fmt.Errorf("%w: invalid run id %q", ErrRunNotFound, runID)
	}
	m.mu.Lock()
	mr, ok := m.runs[runID]
	m.mu.Unlock()
	if ok {
		return mr.snapshot(), nil
	}
	return m.loadMeta(runID)
}

// List returns snapshots of all active and persisted runs sorted by start time.
func (m *Manager) List() ([]JobSnapshot, error) {
	byID := make(map[string]JobSnapshot)

	runsDir := filepath.Join(m.stateDir, "runs")
	entries, err := os.ReadDir(runsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read runs directory: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !runIDRE.MatchString(entry.Name()) {
			continue
		}
		if snap, loadErr := m.loadMeta(entry.Name()); loadErr == nil {
			byID[snap.RunID] = snap
		}
	}

	m.mu.Lock()
	for id, mr := range m.runs {
		byID[id] = mr.snapshot()
	}
	m.mu.Unlock()

	out := make([]JobSnapshot, 0, len(byID))
	for _, snap := range byID {
		snap.normalize()
		out = append(out, snap)
	}
	slices.SortFunc(out, func(a, b JobSnapshot) int {
		if cmp := a.StartedAt.Compare(b.StartedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.RunID, b.RunID)
	})
	return out, nil
}

func (m *Manager) loadSettledMeta(runID string) (JobSnapshot, error) {
	snap, err := m.loadMeta(runID)
	if err != nil {
		return JobSnapshot{}, err
	}
	if snap.State == StateRunning {
		return snap, fmt.Errorf("run %s is marked running on disk but has no live supervisor process: %w", runID, ErrRunNotLive)
	}
	if snap.Hooks.PostExit == hooks.StatusFailed {
		if snap.Error != "" {
			return snap, fmt.Errorf("%w: %s", hooks.ErrHookFailed, snap.Error)
		}
		return snap, hooks.ErrHookFailed
	}
	return snap, nil
}

// Wait blocks until runID finishes or ctx is cancelled.
func (m *Manager) Wait(ctx context.Context, runID string) (JobSnapshot, error) {
	if !runIDRE.MatchString(runID) {
		return JobSnapshot{}, fmt.Errorf("%w: invalid run id %q", ErrRunNotFound, runID)
	}
	m.mu.Lock()
	mr, ok := m.runs[runID]
	m.mu.Unlock()
	if !ok {
		return m.loadSettledMeta(runID)
	}
	select {
	case <-mr.done:
		return mr.snapshot(), mr.persistFailure()
	case <-ctx.Done():
		return mr.snapshot(), ctx.Err()
	}
}

// Stop cancels a running worker's process group and waits for completion.
func (m *Manager) Stop(runID string) (JobSnapshot, error) {
	if !runIDRE.MatchString(runID) {
		return JobSnapshot{}, fmt.Errorf("%w: invalid run id %q", ErrRunNotFound, runID)
	}
	m.mu.Lock()
	mr, ok := m.runs[runID]
	m.mu.Unlock()
	if !ok {
		return m.loadSettledMeta(runID)
	}
	mr.stopRequested.Store(true)
	mr.cancel()
	<-mr.done
	return mr.snapshot(), mr.persistFailure()
}

// Close cancels all active runs, waits for their goroutines, and releases held locks.
func (m *Manager) Close() error {
	m.mu.Lock()
	runs := make([]*managedRun, 0, len(m.runs))
	for _, mr := range m.runs {
		runs = append(runs, mr)
	}
	m.mu.Unlock()

	for _, mr := range runs {
		mr.stopRequested.Store(true)
		mr.cancel()
	}
	m.wg.Wait()
	return m.locker.Close()
}

// ClearHeld removes a durable unproven-exit .held.json marker for workdir after
// verifying that no live writable run in this Manager owns that directory.
func (m *Manager) ClearHeld(workdir string) error {
	if strings.TrimSpace(workdir) == "" {
		return errors.New("workdir is required")
	}
	canonTarget, err := canonWorkdirBestEffort(workdir)
	if err != nil {
		return err
	}

	m.mu.Lock()
	for _, mr := range m.runs {
		mr.mu.Lock()
		active := mr.active
		readonly := mr.snap.Sandbox.Readonly
		runDir := mr.snap.Workdir
		runID := mr.snap.RunID
		mr.mu.Unlock()
		if !active || readonly {
			continue
		}
		canonRun, cerr := canonWorkdirBestEffort(runDir)
		if cerr == nil && canonRun == canonTarget {
			m.mu.Unlock()
			return fmt.Errorf("%w: live writable run %s is active in %s", sandbox.ErrWriterLockHeld, runID, canonTarget)
		}
	}
	m.mu.Unlock()
	return m.locker.ClearHeld(m.stateDir, workdir)
}

// Roles returns a defensive copy of the configured worker roles.
func (m *Manager) Roles() map[string]config.RoleConfig {
	out := make(map[string]config.RoleConfig, len(m.cfg.Roles))
	for name, role := range m.cfg.Roles {
		cloned := role
		cloned.Command = slices.Clone(role.Command)
		cloned.Tools = slices.Clone(role.Tools)
		cloned.EnvAllowlist = slices.Clone(role.EnvAllowlist)
		if role.AllowNetwork != nil {
			v := *role.AllowNetwork
			cloned.AllowNetwork = &v
		}
		out[name] = cloned
	}
	return out
}

func canonWorkdirBestEffort(workdir string) (string, error) {
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return "", fmt.Errorf("resolve workdir: %w", err)
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return filepath.Clean(resolved), nil
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", fmt.Errorf("resolve workdir: %w", rerr)
	}
	return filepath.Clean(abs), nil
}

func (mr *managedRun) persistFailure() error {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	return mr.persistErr
}

func (mr *managedRun) snapshot() JobSnapshot {
	mr.mu.Lock()
	s := mr.snap
	active := mr.active
	mr.mu.Unlock()
	if active {
		applySummary(&s, mr.reducer.Summary())
	}
	s.ChangedPaths = slices.Clone(s.ChangedPaths)
	s.normalize()
	return s
}

func applySummary(s *JobSnapshot, sum Summary) {
	s.Turns = sum.Turns
	s.LastTool = sum.LastTool
	s.Usage = sum.Usage
	s.FinalReply = sum.FinalReply
	s.ReplyTruncated = sum.ReplyTruncated
	s.AssistantStopReason = sum.AssistantStopReason
	s.AssistantError = sum.AssistantError
	s.Lines = sum.Lines
	s.Bytes = sum.Bytes
	s.MalformedLines = sum.MalformedLines
	s.OversizedLines = sum.OversizedLines
	s.SpillBytes = sum.SpillBytes
	s.SpillTruncated = sum.SpillTruncated
}

func (m *Manager) loadMeta(runID string) (snap JobSnapshot, err error) {
	metaPath := filepath.Join(m.stateDir, "runs", runID, "meta.json")
	f, err := os.Open(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return JobSnapshot{}, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
		}
		return JobSnapshot{}, fmt.Errorf("open run metadata: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close run metadata: %w", cerr)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(f, maxMetaBytes+1))
	if err != nil {
		return JobSnapshot{}, fmt.Errorf("read run metadata: %w", err)
	}
	if len(data) > maxMetaBytes {
		return JobSnapshot{}, fmt.Errorf("run metadata exceeds %d bytes", maxMetaBytes)
	}
	if err := jsonv2.Unmarshal(data, &snap); err != nil {
		return JobSnapshot{}, fmt.Errorf("decode run metadata: %w", err)
	}
	snap.normalize()
	return snap, nil
}

func writeMetaAtomic(path string, snap JobSnapshot) (err error) {
	snap.normalize()
	data, err := jsonv2.Marshal(snap)
	if err != nil {
		return fmt.Errorf("encode run metadata: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "meta-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp metadata: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp metadata: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp metadata: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp metadata: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp metadata: %w", err)
	}
	cleanupTmp = false
	return nil
}

func copyParentSession(stateDir, parentRunID, src, dst string) (err error) {
	metaPath := filepath.Join(stateDir, "runs", parentRunID, "meta.json")
	if _, merr := os.Lstat(metaPath); merr != nil {
		if errors.Is(merr, os.ErrNotExist) {
			return fmt.Errorf("%w: run %s was removed before session copy", ErrRunNotFound, parentRunID)
		}
		return fmt.Errorf("lstat parent metadata: %w", merr)
	}
	if src == "" {
		return nil
	}
	info, err := os.Stat(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, merr := os.Lstat(metaPath); merr != nil {
				if errors.Is(merr, os.ErrNotExist) {
					return fmt.Errorf("%w: run %s was removed before session copy", ErrRunNotFound, parentRunID)
				}
				return fmt.Errorf("lstat parent metadata: %w", merr)
			}
			return nil
		}
		return fmt.Errorf("stat parent session: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("parent session path is not a regular file")
	}
	if info.Size() > maxSessionBytes {
		return fmt.Errorf("parent session exceeds %d bytes", maxSessionBytes)
	}

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open parent session: %w", err)
	}
	defer func() {
		if cerr := in.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close parent session: %w", cerr)
		}
	}()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create child session: %w", err)
	}
	defer func() {
		if cerr := out.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close child session: %w", cerr)
		}
	}()

	n, err := io.Copy(out, io.LimitReader(in, maxSessionBytes+1))
	if err != nil {
		return fmt.Errorf("copy session: %w", err)
	}
	if n > maxSessionBytes {
		return fmt.Errorf("parent session exceeds %d bytes", maxSessionBytes)
	}
	return nil
}

func validateWorkdir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("workdir is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve workdir: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("stat workdir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workdir %q is not a directory", abs)
	}
	return abs, nil
}

func newRunID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate run id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

type cappedFileWriter struct {
	mu      sync.Mutex
	file    *os.File
	max     int64
	written int64
}

func (w *cappedFileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	rem := w.max - w.written
	if rem <= 0 {
		return len(p), nil
	}
	chunk := p
	if int64(len(chunk)) > rem {
		chunk = chunk[:rem]
	}
	n, err := w.file.Write(chunk)
	if n > 0 {
		w.written += int64(n)
	}
	if err != nil {
		return len(p), nil
	}
	return len(p), nil
}
