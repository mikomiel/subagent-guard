package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mikomiel/subagent-guard/internal/buildinfo"
	"github.com/mikomiel/subagent-guard/internal/mcpserver"
)

func mcpSubcommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binaryName+" mcp", flag.ContinueOnError)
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
		fmt.Fprintf(stderr, "%s mcp: unexpected arguments: %v\n", binaryName, fs.Args())
		return 2
	}
	resolved := *cfgPath
	if resolved == "" {
		resolved = os.Getenv("SUBAGENT_GUARD_CONFIG")
	}
	if resolved == "" {
		fmt.Fprintf(stderr, "%s mcp: --config or SUBAGENT_GUARD_CONFIG is required\n", binaryName)
		return 2
	}

	if err := runMCPWithTransport(ctx, resolved, &mcp.StdioTransport{}, stderr); err != nil {
		fmt.Fprintf(stderr, "%s mcp: %v\n", binaryName, err)
		return 1
	}
	return 0
}

func runMCPWithTransport(ctx context.Context, cfgPath string, transport mcp.Transport, stderr io.Writer) error {
	mgr, err := loadManager(cfgPath)
	if err != nil {
		return err
	}
	defer func() { _ = mgr.Close() }()

	server := mcpserver.New(&mcp.Implementation{
		Name:    binaryName,
		Version: buildinfo.Version(),
	}, mgr, stderr)

	if err := server.Run(ctx, transport); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
