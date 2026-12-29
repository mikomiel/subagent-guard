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
	"syscall"

	"github.com/mikomiel/subagent-guard/internal/buildinfo"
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
		return writeVersion(stdout, stderr)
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
		return writeVersion(stdout, stderr)
	default:
		fmt.Fprintf(stderr, "%s: unknown command %q\n", binaryName, rest[0])
		return 2
	}
}

func writeVersion(stdout, stderr io.Writer) int {
	payload := versionOutput{
		Name:    binaryName,
		Version: buildinfo.Version(),
	}
	if err := json.NewEncoder(stdout).Encode(payload); err != nil {
		fmt.Fprintf(stderr, "%s: write version output: %v\n", binaryName, err)
		return 1
	}
	return 0
}

func writeUsage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s [options] [command]\n\n", binaryName)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  version    Print version information as JSON")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Options:")
	fmt.Fprintln(w, "  -version, --version    Print version information as JSON")
	fmt.Fprintln(w, "  -h, --help             Print this usage message")
}
