package demo

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
)

// statePrinter writes the human progress lines and summary to w (stdout when
// nil). Structured diagnostics go to the slog records instead.
type statePrinter struct {
	mu sync.Mutex
	w  io.Writer
}

func (p *statePrinter) out() io.Writer {
	if p.w == nil {
		return os.Stdout
	}
	return p.w
}

func (p *statePrinter) Line(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintln(p.out(), text)
}

func (p *statePrinter) Event(provider, state string, extra ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	line := fmt.Sprintf("%-12s %s", provider, state)
	if len(extra) > 0 {
		line += "  " + strings.Join(extra, "  ")
	}
	fmt.Fprintln(p.out(), line)
}

func printAggregate(printer *statePrinter, agg Result) {
	printer.mu.Lock()
	defer printer.mu.Unlock()
	out := printer.out()
	fmt.Fprintln(out)
	fmt.Fprintln(out, "native review summary")
	fmt.Fprintln(out, "run directory:", agg.RunDir)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "provider\toutcome\telapsed\ttermination\tintegrity\tartifact")
	for _, result := range agg.Results {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			result.Provider,
			result.Manifest.Outcome,
			result.Manifest.Elapsed,
			result.Manifest.Termination,
			result.Manifest.CheckoutIntegrity,
			result.Manifest.ArtifactRelativePath,
		)
	}
	_ = w.Flush()
	fmt.Fprintln(out, "side-by-side reviews:", filepath.Join(agg.RunDir, "comparison.md"))
	if agg.ShortProof != nil {
		fmt.Fprintf(out, "cancellation proof: container %s absent=%t host_processes_gone=%t captured_pids=%d\n",
			agg.ShortProof.Container, agg.ShortProof.ContainerAbsent, agg.ShortProof.HostProcessesGone, agg.ShortProof.HostPIDCount)
	}
}

func writeComparison(runDir string, results []providerResult) error {
	var b strings.Builder
	b.WriteString("# Native review comparison\n\n")
	b.WriteString("Successful native bodies only. Failed providers are listed without bodies.\n\n")
	for _, result := range results {
		b.WriteString("## " + result.Provider + "\n\n")
		b.WriteString("- outcome: " + result.Manifest.Outcome + "\n")
		b.WriteString("- termination: " + result.Manifest.Termination + "\n")
		b.WriteString("- elapsed: " + result.Manifest.Elapsed + "\n")
		b.WriteString("- checkout integrity: " + result.Manifest.CheckoutIntegrity + "\n")
		if result.Manifest.Outcome == "success" && result.Manifest.ArtifactRelativePath != "" {
			body, err := os.ReadFile(result.Output)
			if err != nil {
				b.WriteString("\n_native body could not be read_\n\n")
				continue
			}
			b.WriteString("\n")
			b.Write(body)
			if len(body) == 0 || body[len(body)-1] != '\n' {
				b.WriteByte('\n')
			}
			b.WriteString("\n")
		} else {
			b.WriteString("\n_no retained native body_\n\n")
		}
	}
	return os.WriteFile(filepath.Join(runDir, "comparison.md"), []byte(b.String()), 0o600)
}
