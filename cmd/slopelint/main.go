package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/manuel-huez/slopelint"
	"github.com/manuel-huez/slopelint/internal/lint"
	"github.com/manuel-huez/slopelint/internal/lint/observe"
	"golang.org/x/tools/go/analysis/singlechecker"
)

const (
	defaultMaxStates = 32
	exitFailure      = 1
	exitUsage        = 2
	exitIssues       = 3
	exitInterrupted  = 130

	// Cancellation kills Codex processes at once; structural lint holds no
	// outside resources, so exit after this grace instead of waiting for it.
	interruptGrace = 2 * time.Second
)

type similarityMode uint8

const (
	similarityLocal similarityMode = iota
	similarityCI
	similarityOff
)

func main() {
	if analysisDriverRequested(os.Args[1:]) {
		singlechecker.Main(slopelint.Analyzer)
		return
	}

	// Non-interactive shells start background jobs with SIGINT ignored. Handle it
	// anyway: Ctrl-C on a parallel check script must stop Codex spend, not leave
	// an orphaned slopelint generating descriptions.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	done := make(chan int, 1)

	go func() { done <- runStandalone(ctx, os.Args[1:], os.Stdout, os.Stderr) }()

	var code int

	select {
	case code = <-done:
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(interruptGrace):
		}

		_, _ = fmt.Fprintln(os.Stderr, "slopelint: stopped by signal")
		code = exitInterrupted
	}

	stop()
	os.Exit(code)
}

func analysisDriverRequested(args []string) bool {
	driverFlags := map[string]struct{}{
		"V":          {},
		"all":        {},
		"c":          {},
		"cpuprofile": {},
		"debug":      {},
		"diff":       {},
		"fix":        {},
		"flags":      {},
		"memprofile": {},
		"source":     {},
		"tags":       {},
		"test":       {},
		"trace":      {},
		"v":          {},
	}

	for _, arg := range args {
		if arg == "help" {
			return true
		}

		if arg == "--" {
			break
		}

		if strings.HasPrefix(arg, "-") {
			name := strings.TrimLeft(arg, "-")
			name, _, _ = strings.Cut(name, "=")

			if _, ok := driverFlags[name]; ok {
				return true
			}
		}

		if strings.HasSuffix(arg, ".cfg") {
			return true
		}
	}

	return false
}

func runStandalone(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("slopelint", flag.ContinueOnError)
	flags.SetOutput(stderr)

	maxStates := flags.Int(
		"max-states",
		defaultMaxStates,
		"maximum number of symbolic states before widening",
	)
	jsonOutput := flags.Bool("json", false, "emit repository-aware JSON diagnostics")
	cacheEnabled := flags.Bool("cache", true, "reuse cached analysis for unchanged packages")
	explain := flags.Bool(
		"explain-branches",
		false,
		"compare Go edits, show counterexamples, test constraints and cascading simplifications (implies -closed-world)",
	)
	closedWorld := flags.Bool(
		"closed-world",
		false,
		"check dead code, inputs and results using the module's main packages as all production entrypoints (run ./... from the module root)",
	)

	printVersion := flags.Bool("version", false, "print the slopelint version and exit")

	if err := flags.Parse(args); err != nil {
		return exitUsage
	}

	if *printVersion {
		_, err := fmt.Fprintf(stdout, "slopelint %s %s\n", buildVersion(), runtime.Version())
		if err != nil {
			return exitFailure
		}

		return 0
	}

	patterns := flags.Args()

	wholeProgram := *closedWorld || *explain
	if message := standaloneUsageError(patterns, wholeProgram); message != "" {
		if _, err := fmt.Fprintln(stderr, message); err != nil {
			return exitFailure
		}

		return exitUsage
	}

	cacheActive := *cacheEnabled && lint.CacheEnabledFromEnv()

	options := lint.Options{
		MaxStates:    *maxStates,
		CacheEnabled: cacheActive,
		ClosedWorld:  wholeProgram,
	}
	if *explain {
		options.BranchReport = new(observe.Report)
	}

	similarityOptions, err := similarityOptionsFromEnv(cacheActive)
	if err != nil {
		return reportStandaloneError(stderr, err)
	}

	issues, err := lint.LintRepository(ctx, patterns, ".", options, similarityOptions)
	if err != nil {
		return reportStandaloneError(stderr, err)
	}

	return writeResults(stdout, stderr, *jsonOutput, issues, options.BranchReport)
}

func writeResults(
	stdout, stderr io.Writer,
	asJSON bool,
	issues []lint.Issue,
	report *observe.Report,
) int {
	var err error
	if asJSON {
		err = writeJSONIssues(stdout, issues, report)
	} else {
		err = writeStandaloneIssues(stderr, issues)
		if err == nil && report != nil {
			err = writeBranchReport(stderr, report)
		}
	}

	if err != nil {
		return reportStandaloneError(stderr, err)
	}

	if slices.ContainsFunc(
		issues,
		func(issue lint.Issue) bool { return lint.RuleSeverity(issue.Kind) == lint.SeverityError },
	) {
		_, _ = fmt.Fprintln(stderr, lint.IgnoreHint)

		return exitIssues
	}

	return 0
}

// standaloneUsageError returns why the arguments cannot run, or "". Closed-
// world dead code treats the scan as the whole program, so a partial scan
// would report code that unscanned packages use.
func standaloneUsageError(patterns []string, closedWorld bool) string {
	if len(patterns) == 0 {
		return "usage: slopelint [flags] [package patterns]"
	}

	if !closedWorld {
		return ""
	}

	if _, err := os.Stat("go.mod"); err != nil || !slices.Equal(patterns, []string{"./..."}) {
		return "slopelint: -closed-world needs the whole module: run `slopelint -closed-world ./...` from the module root"
	}

	return ""
}

// similarityOptionsFromEnv returns nil when SLOPELINT_SIMILARITY or CI markers
// turn semantic similarity off.
func similarityOptionsFromEnv(cacheActive bool) (*lint.SimilarityOptions, error) {
	mode, err := similarityModeFromEnv()
	if err != nil || mode == similarityOff {
		return nil, err
	}

	// Empty values keep the defaults tuned in the lint package.
	var threshold float64
	if value := strings.TrimSpace(os.Getenv("SLOPELINT_SIMILARITY_THRESHOLD")); value != "" {
		threshold, err = strconv.ParseFloat(value, 64)
		if err != nil || !(threshold > 0 && threshold < 1) {
			return nil, fmt.Errorf(
				"SLOPELINT_SIMILARITY_THRESHOLD must be a number between 0 and 1; got %q",
				value,
			)
		}
	}

	return &lint.SimilarityOptions{
		CI:             mode == similarityCI,
		CacheEnabled:   cacheActive,
		EmbeddingModel: strings.TrimSpace(os.Getenv("SLOPELINT_EMBEDDING_MODEL")),
		Threshold:      threshold,
	}, nil
}

// buildVersion returns the module version stamped by go install or go build;
// go run builds report "(devel)".
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}

	return "(devel)"
}

func reportStandaloneError(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintf(stderr, "slopelint: %v\n", err)
	return exitFailure
}

// writeStandaloneIssues prints findings grouped by rule. Each group states
// once what the rule finds and how to fix it; its lines carry only what
// differs per finding, and keep the path:line:col prefix editors open.
func writeStandaloneIssues(stderr io.Writer, issues []lint.Issue) error {
	byKind := make(map[string][]lint.Issue)
	for _, issue := range issues {
		byKind[issue.Kind] = append(byKind[issue.Kind], issue)
	}

	var (
		out      strings.Builder
		warnings int
	)

	kinds := slices.SortedFunc(maps.Keys(byKind), func(a, b string) int {
		return cmp.Or(cmp.Compare(lint.RuleSeverity(a), lint.RuleSeverity(b)), cmp.Compare(a, b))
	})
	for _, kind := range kinds {
		severity := lint.RuleSeverity(kind)
		finds, fix := lint.RuleGuide(kind)

		group := byKind[kind]
		if severity == lint.SeverityWarning {
			warnings += len(group)
		}

		if finds != "" {
			kind += ": " + finds
		}

		fmt.Fprintf(&out, "[%s] %s (%d)\n", severity, kind, len(group))

		if fix != "" {
			if severity == lint.SeverityError {
				fix = "Fix: " + fix
			}

			fmt.Fprintf(&out, "  %s\n", fix)
		}

		for _, issue := range group {
			fmt.Fprintf(&out, "  %s: %s\n", lint.FormatIssuePosition(issue), issue.Message)
		}

		out.WriteString("\n")
	}

	if len(issues) > 0 {
		fmt.Fprintf(&out, "slopelint: errors=%d warnings=%d\n", len(issues)-warnings, warnings)
	}

	_, err := io.WriteString(stderr, out.String())

	return err
}

func writeRemovals(b *strings.Builder, removals []observe.Removal) {
	if len(removals) == 0 {
		return
	}

	largest := removals[0]
	fmt.Fprintf(b,
		"  Simulated %d removals independently. Largest spans %d source lines at %s\n",
		len(removals), largest.Lines, largest.Position)

	queued := 0

	for _, removal := range removals {
		if removal.Delivery != nil {
			queued++
		}
	}

	if queued > 0 {
		fmt.Fprintf(
			b,
			"  Unreachable queue fallbacks %d. See branches.removals[].delivery with -json\n",
			queued,
		)
	}
}

func writeConsolidations(b *strings.Builder, report *observe.Report) {
	if len(report.Consolidations) > 0 {
		first := report.Consolidations[0]
		checked := 0

		for _, c := range report.Consolidations {
			if c.Implementation != nil {
				checked++
			}
		}

		fmt.Fprintf(
			b,
			"  %d consolidation proposals, %d with type-checked edits. Largest projected saving is %d lines at %s. See branches.consolidations with -json\n",
			len(report.Consolidations),
			checked,
			first.NetLines,
			first.Groups[0].Siblings[0].Position,
		)

		if c := report.Combined; c != nil {
			fmt.Fprintf(
				b,
				"  %d proposals (%d source edits) type-check together. The combined change %s\n",
				c.Proposals,
				c.EditCount,
				c.Reduction(),
			)
		}
	}
}

func writeBranchReport(out io.Writer, report *observe.Report) error {
	var b strings.Builder
	if search := report.Comparisons; search.Functions > 0 {
		fmt.Fprintf(
			&b,
			"Go similarity search indexed %d of %d functions, compared %d function pairs and %d section pairs\n",
			search.Indexed,
			search.Functions,
			search.Pairs,
			search.Sections,
		)

		if search.Limited > 0 {
			fmt.Fprintf(&b, "  Size or candidate limits affected %d functions\n", search.Limited)
		}
	}

	writeConsolidations(&b, report)

	if report.Unavailable != "" {
		_, err := fmt.Fprintln(out, b.String()+report.Unavailable)
		return err
	}

	if len(report.Refactorings) > 0 {
		fmt.Fprintf(
			&b,
			"  %d structural alternatives. See steps, differences and limits in branches.refactorings with -json\n",
			len(report.Refactorings),
		)
	}

	fmt.Fprintf(
		&b,
		"Go test input analysis examined %d decisions in %d functions\n",
		report.Decisions,
		report.Functions,
	)
	fmt.Fprintf(
		&b,
		"  One outcome %d, both outcomes %d, unresolved %d\n",
		report.Fixed,
		report.Both,
		report.Unknown,
	)
	fmt.Fprintf(
		&b,
		"  Go test predicates %d, failure sites %d, known results on at least one input %d\n"+
			"  Predicates with required outcomes %d, traced to incompatible branch outcomes %d\n",
		report.Assertions,
		report.FailureSites,
		report.Evaluated,
		report.Constrained,
		report.Traced,
	)
	fmt.Fprintf(
		&b,
		"  Compared %d of %d candidate edits, %d equivalent, %d preserve test outcomes\n"+
			"  If reached, %d change a passing check, %d force failure with unknown baseline\n"+
			"  %d show a different function return only, %d unresolved\n",
		report.Edits,
		report.Candidates,
		report.Equivalent,
		report.Unasserted,
		report.Rejected,
		report.Required,
		report.Different,
		report.Edits-report.Equivalent-report.Unasserted-report.Rejected-report.Required-report.Different,
	)
	fmt.Fprintf(
		&b,
		"  Modeled %d edits. Found %d counterexamples at function entry. See branches.changes with -json\n",
		report.Modeled,
		report.Counterexamples,
	)

	if len(report.TestOverlap) > 0 {
		fmt.Fprintf(
			&b,
			"  %d groups of tests reject the same changes if reached. See branches.testOverlap with -json\n",
			len(report.TestOverlap),
		)
	}

	fmt.Fprintf(
		&b,
		"  Indexed %d cases from %d of %d Go tests for duplicate checks\n",
		report.IndexedCases, report.IndexedTests, report.Tests,
	)

	if report.UnverifiedMatches > 0 {
		fmt.Fprintf(
			&b,
			"  Skipped %d matching cases with unproven repeatability\n",
			report.UnverifiedMatches,
		)
	}

	writeRemovals(&b, report.Removals)

	if len(report.Inputs) > 0 {
		fmt.Fprintf(
			&b,
			"  Traced %d fields. See production reads and test assignments in branches.inputs with -json\n",
			len(report.Inputs),
		)

		input := report.Inputs[0]
		if impact := input.Impact; impact != nil {
			fmt.Fprintf(
				&b,
				"  If %s is always zero in production, inspect %d lines (%d including test dependencies) at %s\n",
				input.Field,
				impact.Lines,
				input.ExposedLines,
				input.Position,
			)
		}
	}

	writeObstacles(&b, "Unresolved production decisions", report.Obstacles)
	writeObstacles(&b, "Unresolved test predicates", report.AssertionObstacles)

	_, err := io.WriteString(out, b.String())

	return err
}

func writeObstacles(b *strings.Builder, label string, rows []observe.Obstacle) {
	if len(rows) == 0 {
		return
	}

	b.WriteString(label + "\n")

	for _, row := range rows {
		fmt.Fprintf(b, "  %d with %s (%d as sole cause)  %s\n",
			row.Decisions, row.Reason, row.Alone, row.Example)
	}
}

func similarityModeFromEnv() (similarityMode, error) {
	// Explicit override keeps local reproductions possible inside CI environments.
	value := strings.ToLower(strings.TrimSpace(os.Getenv("SLOPELINT_SIMILARITY")))
	switch value {
	case "local":
		return similarityLocal, nil
	case "ci":
		return similarityCI, nil
	case "off":
		return similarityOff, nil
	case "":
		// Cloudflare Workers Builds and Pages expose provider-specific markers in
		// addition to CI. Check all markers because build variables can be overridden.
		for _, name := range []string{"CI", "WORKERS_CI", "CF_PAGES"} {
			signal := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
			if signal != "" && signal != "0" && signal != "false" &&
				signal != "off" && signal != "no" {
				return similarityCI, nil
			}
		}

		return similarityLocal, nil
	default:
		return similarityLocal, fmt.Errorf(
			"SLOPELINT_SIMILARITY must be local, ci, or off; got %q",
			value,
		)
	}
}

type standaloneJSONIssue struct {
	Position string `json:"position"`
	Kind     string `json:"kind"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
}

type standaloneJSONRule struct {
	Finds string `json:"finds"`
	Fix   string `json:"fix,omitempty"`
}

// writeJSONIssues adds the guide of each reported rule once, as text output
// does.
func writeJSONIssues(out io.Writer, issues []lint.Issue, report *observe.Report) error {
	encoded := struct {
		Issues   []standaloneJSONIssue         `json:"issues"`
		Rules    map[string]standaloneJSONRule `json:"rules"`
		Branches *observe.Report               `json:"branches,omitempty"`
	}{
		Branches: report,
		Issues:   make([]standaloneJSONIssue, 0, len(issues)),
		Rules:    make(map[string]standaloneJSONRule),
	}

	for _, issue := range issues {
		encoded.Issues = append(encoded.Issues, standaloneJSONIssue{
			Position: lint.FormatIssuePosition(issue),
			Kind:     issue.Kind,
			Message:  issue.Message,
			Severity: lint.RuleSeverity(issue.Kind),
		})

		finds, fix := lint.RuleGuide(issue.Kind)
		encoded.Rules[issue.Kind] = standaloneJSONRule{Finds: finds, Fix: fix}
	}

	return json.NewEncoder(out).Encode(encoded)
}
