package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/mikomiel/subagent-guard/internal/buildinfo"
	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/preflight"
	"github.com/mikomiel/subagent-guard/internal/runner"
)

const binaryName = "subagent-guard"

type versionOutput struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if err := ctx.Err(); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return 1
	}

	fs := flag.NewFlagSet(binaryName, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	showVersion := fs.Bool("version", false, "print version information as JSON")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeUsage(stdout)
			return 0
		}
		return 2
	}

	rest := fs.Args()
	if *showVersion {
		if len(rest) != 0 {
			fmt.Fprintf(stderr, "%s: unexpected arguments with --version: %v\n", binaryName, rest)
			return 2
		}
		return writeJSON(stdout, stderr, versionOutput{Name: binaryName, Version: buildinfo.Version()})
	}

	if len(rest) == 0 {
		writeUsage(stderr)
		return 2
	}

	switch rest[0] {
	case "version":
		if len(rest) != 1 {
			fmt.Fprintf(stderr, "%s: unexpected arguments for version: %v\n", binaryName, rest[1:])
			return 2
		}
		return writeJSON(stdout, stderr, versionOutput{Name: binaryName, Version: buildinfo.Version()})
	case "run":
		return runSubcommand(ctx, rest[1:], stdout, stderr)
	case "continue":
		return continueSubcommand(ctx, rest[1:], stdout, stderr)
	case "status":
		return statusSubcommand(rest[1:], stdout, stderr)
	case "check":
		return preflightSubcommand(ctx, preflight.ModeCheck, rest[1:], stdout, stderr)
	case "doctor":
		return preflightSubcommand(ctx, preflight.ModeDoctor, rest[1:], stdout, stderr)
	case "unlock":
		return unlockSubcommand(rest[1:], stdout, stderr)
	case "mcp":
		return mcpSubcommand(ctx, rest[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "%s: unknown command %q\n", binaryName, rest[0])
		return 2
	}
}

func runSubcommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binaryName+" run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	cfgPath := fs.String("config", "", "path to JSON config file")
	role := fs.String("role", "", "configured role name")
	workdir := fs.String("workdir", "", "worker directory")
	prompt := fs.String("prompt", "", "task prompt")
	waitMemory := fs.Bool("wait-memory", false, "wait until MemAvailable headroom recovers")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return 0
		}
		return 2
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintf(stderr, "%s run: unexpected arguments: %v\n", binaryName, fs.Args())
		return 2
	}
	if *cfgPath == "" || *role == "" || *workdir == "" {
		fmt.Fprintf(stderr, "%s run: --config, --role, and --workdir are required\n", binaryName)
		return 2
	}

	mgr, err := loadManager(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s run: %v\n", binaryName, err)
		return 1
	}
	defer func() { _ = mgr.Close() }()

	snap, runErr := mgr.RunSync(ctx, runner.SpawnRequest{
		Role:       *role,
		Workdir:    *workdir,
		Prompt:     *prompt,
		WaitMemory: *waitMemory,
	})
	if snap.RunID != "" {
		if code := writeJSON(stdout, stderr, snap); code != 0 {
			return code
		}
	}
	if runErr != nil {
		fmt.Fprintf(stderr, "%s run: %v\n", binaryName, runErr)
		return 1
	}
	if snap.State != runner.StateCompleted {
		return 1
	}
	return 0
}

func continueSubcommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binaryName+" continue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	cfgPath := fs.String("config", "", "path to JSON config file")
	runID := fs.String("run-id", "", "parent run identifier")
	prompt := fs.String("prompt", "", "follow-up prompt")
	workdir := fs.String("workdir", "", "optional override worker directory")
	waitMemory := fs.Bool("wait-memory", false, "wait until MemAvailable headroom recovers")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return 0
		}
		return 2
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintf(stderr, "%s continue: unexpected arguments: %v\n", binaryName, fs.Args())
		return 2
	}
	if *cfgPath == "" || *runID == "" {
		fmt.Fprintf(stderr, "%s continue: --config and --run-id are required\n", binaryName)
		return 2
	}

	mgr, err := loadManager(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s continue: %v\n", binaryName, err)
		return 1
	}
	defer func() { _ = mgr.Close() }()

	snap, err := mgr.Continue(ctx, runner.ContinueRequest{
		ParentRunID: *runID,
		Prompt:      *prompt,
		Workdir:     *workdir,
		WaitMemory:  *waitMemory,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s continue: %v\n", binaryName, err)
		return 1
	}
	waited, waitErr := mgr.Wait(ctx, snap.RunID)
	if waitErr != nil {
		waited, _ = mgr.Stop(snap.RunID)
	}
	if code := writeJSON(stdout, stderr, waited); code != 0 {
		return code
	}
	if waitErr != nil {
		fmt.Fprintf(stderr, "%s continue: %v\n", binaryName, waitErr)
		return 1
	}
	if waited.State != runner.StateCompleted {
		return 1
	}
	return 0
}

func preflightSubcommand(ctx context.Context, mode string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binaryName+" "+mode, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	cfgPath := fs.String("config", "", "path to JSON config file (or set SUBAGENT_GUARD_CONFIG)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return 0
		}
		return 2
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintf(stderr, "%s %s: unexpected arguments: %v\n", binaryName, mode, fs.Args())
		return 2
	}
	resolved := *cfgPath
	if resolved == "" {
		resolved = os.Getenv("SUBAGENT_GUARD_CONFIG")
	}
	if resolved == "" {
		fmt.Fprintf(stderr, "%s %s: --config or SUBAGENT_GUARD_CONFIG is required\n", binaryName, mode)
		return 2
	}

	cfg, loadErr := config.LoadFile(resolved)
	report := preflight.Run(ctx, preflight.Options{
		Mode:       mode,
		ConfigPath: resolved,
		Config:     cfg,
		ConfigErr:  loadErr,
	})
	if code := writeJSON(stdout, stderr, report); code != 0 {
		return code
	}
	if !report.OK {
		return 1
	}
	return 0
}

type statusRoleSummary struct {
	Name      string   `json:"name"`
	Backend   string   `json:"backend"`
	Readonly  bool     `json:"readonly"`
	Tools     []string `json:"tools"`
	MaxHeapMB int      `json:"max_heap_mb"`
	TimeoutS  int      `json:"timeout_s"`
}

type statusListOutput struct {
	Runs  []runner.JobSnapshot `json:"runs"`
	Roles []statusRoleSummary  `json:"roles"`
}

func statusSubcommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binaryName+" status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	cfgPath := fs.String("config", "", "path to JSON config file")
	runID := fs.String("run-id", "", "run identifier")
	all := fs.Bool("all", false, "list all known runs and configured role summaries")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return 0
		}
		return 2
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintf(stderr, "%s status: unexpected arguments: %v\n", binaryName, fs.Args())
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintf(stderr, "%s status: --config is required\n", binaryName)
		return 2
	}
	if *runID != "" && *all {
		fmt.Fprintf(stderr, "%s status: use either --run-id or --all\n", binaryName)
		return 2
	}

	mgr, err := loadManager(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s status: %v\n", binaryName, err)
		return 1
	}
	if *runID == "" {
		runs, lerr := mgr.List()
		if lerr != nil {
			fmt.Fprintf(stderr, "%s status: %v\n", binaryName, lerr)
			return 1
		}
		if runs == nil {
			runs = []runner.JobSnapshot{}
		}
		rolesCfg := mgr.Roles()
		names := make([]string, 0, len(rolesCfg))
		for name := range rolesCfg {
			names = append(names, name)
		}
		slices.Sort(names)
		roles := make([]statusRoleSummary, 0, len(names))
		for _, name := range names {
			role := rolesCfg[name]
			tools := slices.Clone(role.Tools)
			if tools == nil {
				tools = []string{}
			}
			roles = append(roles, statusRoleSummary{
				Name:      name,
				Backend:   role.Backend,
				Readonly:  role.Readonly,
				Tools:     tools,
				MaxHeapMB: role.MaxHeapMB,
				TimeoutS:  role.TimeoutS,
			})
		}
		return writeJSON(stdout, stderr, statusListOutput{Runs: runs, Roles: roles})
	}
	snap, err := mgr.Status(*runID)
	if err != nil {
		fmt.Fprintf(stderr, "%s status: %v\n", binaryName, err)
		return 1
	}
	return writeJSON(stdout, stderr, snap)
}

type unlockOutput struct {
	Workdir string `json:"workdir"`
	Cleared bool   `json:"cleared"`
}

func unlockSubcommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binaryName+" unlock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	cfgPath := fs.String("config", "", "path to JSON config file")
	workdir := fs.String("workdir", "", "workspace directory whose unproven-exit hold should be cleared")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return 0
		}
		return 2
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintf(stderr, "%s unlock: unexpected arguments: %v\n", binaryName, fs.Args())
		return 2
	}
	if *cfgPath == "" || *workdir == "" {
		fmt.Fprintf(stderr, "%s unlock: --config and --workdir are required\n", binaryName)
		return 2
	}

	mgr, err := loadManager(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s unlock: %v\n", binaryName, err)
		return 1
	}
	if err := mgr.ClearHeld(*workdir); err != nil {
		fmt.Fprintf(stderr, "%s unlock: %v\n", binaryName, err)
		return 1
	}
	return writeJSON(stdout, stderr, unlockOutput{Workdir: *workdir, Cleared: true})
}

func loadManager(cfgPath string) (*runner.Manager, error) {
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	return runner.NewManager(runner.Options{Config: cfg})
}

func writeJSON(stdout, stderr io.Writer, v any) int {
	if err := json.NewEncoder(stdout).Encode(v); err != nil {
		fmt.Fprintf(stderr, "%s: write json output: %v\n", binaryName, err)
		return 1
	}
	return 0
}

func writeUsage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s [options] [command]\n\n", binaryName)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  run        Run a configured worker synchronously and print JSON summary")
	fmt.Fprintln(w, "  continue   Continue a proven completed run and print JSON summary")
	fmt.Fprintln(w, "  status     Print JSON status for a run identifier, or list all runs and roles without --run-id")
	fmt.Fprintln(w, "  check      Validate configuration and local paths offline and print JSON report")
	fmt.Fprintln(w, "  doctor     Validate configuration plus live host prerequisites and print JSON report")
	fmt.Fprintln(w, "  unlock     Clear a durable unproven-exit writer hold for a workdir")
	fmt.Fprintln(w, "  mcp        Serve the stdio MCP server")
	fmt.Fprintln(w, "  version    Print version information as JSON")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Options:")
	fmt.Fprintln(w, "  -version, --version    Print version information as JSON")
	fmt.Fprintln(w, "  -h, --help             Print this usage message")
}
