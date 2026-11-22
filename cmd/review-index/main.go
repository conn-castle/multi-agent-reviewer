// review-index loads a local mirror of MAR's retained review files.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "load" {
		fmt.Fprintln(stderr, "usage: review-index load --source-dir DIR [--rebuild] [--report-json FILE]")
		return 1
	}
	flags := flag.NewFlagSet("review-index load", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source-dir", "", "local artifact mirror")
	rebuild := flags.Bool("rebuild", false, "rebuild the mar_index schema")
	reportPath := flags.String("report-json", "", "write coverage as JSON")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if *source == "" || flags.NArg() != 0 {
		flags.Usage()
		return 1
	}
	var reportDir, reportName string
	if *reportPath != "" {
		var err error
		if reportDir, reportName, err = reportDestination(*source, *reportPath); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	report, err := reviewindex.Load(ctx, postgres.URLFromEnv(), *source, *rebuild)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err = report.WriteMarkdown(stdout); err != nil {
		fmt.Fprintln(stderr, "could not write Markdown coverage report")
		return 1
	}
	if *reportPath != "" {
		if err = writeJSON(reportDir, reportName, report); err != nil {
			fmt.Fprintln(stderr, "could not write JSON coverage report:", err)
			return 1
		}
	}
	if report.Incomplete() {
		fmt.Fprintln(stderr, "review-index load is incomplete: one or more runs failed to load (load_failed in the coverage report)")
		return 1
	}
	if report.HasGaps() {
		return 2
	}
	return 0
}

// reportDestination resolves the report's parent directory once, from the
// path as given, so the containment check, the temporary file and the rename
// all use the same directory. The loader never writes into its source.
func reportDestination(source, path string) (string, string, error) {
	parent, name := ".", path
	if i := strings.LastIndexByte(path, filepath.Separator); i >= 0 {
		parent, name = path[:i], path[i+1:]
		if parent == "" {
			parent = string(filepath.Separator)
		}
	}
	if name == "" || name == "." || name == ".." {
		return "", "", errors.New("--report-json must name a file")
	}
	dir, err := resolve(parent)
	root, rootErr := resolve(source)
	if err = errors.Join(err, rootErr); err != nil {
		return "", "", fmt.Errorf("could not check --report-json against --source-dir: %w", err)
	}
	if rel, err := filepath.Rel(root, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", errors.New("--report-json must name a file outside --source-dir")
	}
	return dir, name, nil
}

// resolve returns the absolute path with every symlink and parent component
// resolved as the kernel would.
func resolve(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

func writeJSON(dir, name string, report reviewindex.Report) error {
	f, err := os.CreateTemp(dir, ".review-index-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = errors.Join(report.WriteJSON(f), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}
