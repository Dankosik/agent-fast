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
	"strings"
	"syscall"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/edit"
	"github.com/Dankosik/agent-fast/internal/mcp"
	"github.com/Dankosik/agent-fast/internal/search"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

// Version is set at build time via -ldflags "-X main.Version=vX.Y.Z".
var Version = "0.5.0-dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	switch args[0] {
	case "snapshot":
		return cmdSnapshot(args[1:])
	case "mcp":
		return cmdMCP(args[1:])
	case "search":
		return cmdSearch(args[1:])
	case "edit":
		return cmdEdit(args[1:])
	case "hook-config":
		return cmdHookConfig(args[1:])
	case "doctor":
		return cmdDoctor(args[1:])
	case "install-plugin":
		return cmdInstallPlugin(args[1:])
	case "version", "-v", "--version":
		fmt.Printf("agent-fast %s\n", Version)
		return 0
	case "-h", "--help", "help":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", args[0])
		printUsage()
		return 2
	}
}

func printUsage() {
	fmt.Print(`agent-fast — Fast cross-agent SessionStart/SubagentStart snapshot + minimal batch MCP for Antigravity

Usage:
  agent-fast snapshot [--agent auto|agy|claude|codex|cursor|gemini|opencode|qwen|plain] [--cwd dir] [--max-bytes 1500] [--compact] [--post-compact] [--no-tree] [--export-env] [--skip-agent-types list]
      Run as a SessionStart/SubagentStart/PostCompact/CwdChanged hook (reads stdin JSON non-blockingly, always fails open).

  agent-fast mcp [--tools batch_search,apply_edits] [--schema-compat standard|minimal]
      Start the zero-dependency Stdio MCP server (<=8.8KB inline cap).

  agent-fast search [--cwd dir] [--text pat] [--regex pat] [--glob pat] [--fuzzy pat] [--git cmd]
      Run one or more search queries concurrently from the CLI.

  agent-fast edit [--cwd dir] [--dry-run] [--best-effort] [--verify cmd]
      Apply atomic/bestEffort multi-file JSON edits read from stdin.

  agent-fast hook-config [--agent agy|claude|codex|cursor|gemini|opencode|qwen] [--bin path] [--subagent] [--export-env] [--cwd-changed]
      Print a ready-to-merge hook JSON snippet (or zero-dep ESM plugin for opencode).

  agent-fast doctor [--cwd dir]
      Verify snapshot health, latency, determinism, and installed agent hooks (read-only).

  agent-fast install-plugin [--target dir] [--bin path] [--tools batch_search,apply_edits]
      Install the lightweight Antigravity plugin (default: ~/.gemini/config/plugins/agent-fast).

  agent-fast version
      Print binary version.
`)
}

func cmdSnapshot(args []string) int {
	var stdinReader io.Reader
	if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) == 0 {
		stdinReader = os.Stdin
	}
	return runSnapshot(args, stdinReader, os.Stdout, os.Stderr)
}

func runSnapshot(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agentRaw := fs.String("agent", "auto", "Target agent format: auto|agy|claude|codex|cursor|gemini|opencode|qwen|plain")
	cwdFlag := fs.String("cwd", "", "Workspace directory override")
	maxBytes := fs.Int("max-bytes", budget.DefaultSnapshotMaxBytes, "Maximum UTF-8 bytes")
	compactFlag := fs.Bool("compact", false, "Emit compact subagent snapshot (default 500 B, 1-level tree)")
	postCompactFlag := fs.Bool("post-compact", false, "Emit post-compaction refresh snapshot (prioritizes live git/handoff state, 1-level tree)")
	noTreeFlag := fs.Bool("no-tree", false, "Omit tree: section for ultra-minimal state and tooling snapshots")
	exportEnvFlag := fs.Bool("export-env", false, "Export zero-token shell env defaults (CLAUDE_ENV_FILE on Claude Code, env map on Cursor)")
	skipAgentTypesRaw := fs.String("skip-agent-types", "", "Comma-separated SubagentStart agent_type names to skip")
	if err := fs.Parse(args); err != nil {
		// Fail open for hook safety unless explicitly asking for help.
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stderr, "Usage: agent-fast snapshot [--agent auto|agy|claude|codex|cursor|gemini|opencode|qwen|plain] [--cwd dir] [--max-bytes 1500] [--compact] [--post-compact] [--no-tree] [--export-env] [--skip-agent-types list]")
			return 0
		}
		fmt.Fprint(stdout, "{}\n")
		return 0
	}

	agentFmt, ok := snapshot.ParseAgentFormat(*agentRaw)
	if !ok {
		fmt.Fprint(stdout, "{}\n")
		return 0
	}

	maxBytesSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "max-bytes" {
			maxBytesSet = true
		}
	})

	opts := snapshot.DefaultOptions()
	opts.Agent = agentFmt
	opts.Compact = *compactFlag
	opts.PostCompact = *postCompactFlag
	opts.NoTree = *noTreeFlag
	opts.ExportEnv = *exportEnvFlag
	if rawSkip := strings.TrimSpace(*skipAgentTypesRaw); rawSkip != "" {
		for _, tok := range strings.Split(rawSkip, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				opts.SkipAgentTypes = append(opts.SkipAgentTypes, t)
			}
		}
	}
	if maxBytesSet && *maxBytes > 0 {
		opts.MaxBytes = *maxBytes
	}

	procCwd, _ := os.Getwd()
	opts.ProcessCwd = procCwd

	fallbackCwd := strings.TrimSpace(*cwdFlag)
	if fallbackCwd == "" && (stdin == nil || agentFmt == snapshot.AgentPlain) {
		fallbackCwd = procCwd
	}

	out := snapshot.RunHook(context.Background(), stdin, agentFmt, fallbackCwd, opts)
	fmt.Fprint(stdout, out)
	return 0
}

func cmdMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	toolsRaw := fs.String("tools", "", "Comma-separated tools to expose (default: batch_search,apply_edits; env: AGENT_FAST_TOOLS)")
	schemaCompat := fs.String("schema-compat", "standard", "Schema compatibility: standard|minimal")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rawTools := strings.TrimSpace(*toolsRaw)
	if rawTools == "" {
		rawTools = strings.TrimSpace(os.Getenv("AGENT_FAST_TOOLS"))
	}
	var selectedTools []string
	if rawTools != "" {
		parsed, err := mcp.ParseToolsFilter(rawTools)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 2
		}
		selectedTools = parsed
	}

	minimal := false
	switch strings.ToLower(strings.TrimSpace(*schemaCompat)) {
	case "", "standard":
	case "minimal":
		minimal = true
	default:
		fmt.Fprintf(os.Stderr, "Error: invalid --schema-compat %q (expected standard|minimal)\n", *schemaCompat)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := mcp.NewServer(mcp.Options{
		Version:     Version,
		Tools:       selectedTools,
		MinimalMode: minimal,
	})
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

type multiString []string

func (m *multiString) String() string { return strings.Join(*m, ",") }
func (m *multiString) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func cmdSearch(args []string) int {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	cwdFlag := fs.String("cwd", "", "Workspace directory (default: current working directory)")
	outputMode := fs.String("mode", "content", "Output mode: content|files_with_matches|count")
	maxChars := fs.Int("max-chars", budget.DefaultInlineMaxBytes, "Max UTF-8 output bytes")
	var texts, regexes, globs, fuzzies, gits multiString
	fs.Var(&texts, "text", "Literal text search query (repeatable)")
	fs.Var(&regexes, "regex", "Regex search query (repeatable)")
	fs.Var(&globs, "glob", "Glob path search query (repeatable)")
	fs.Var(&fuzzies, "fuzzy", "Fuzzy path search query (repeatable)")
	fs.Var(&gits, "git", "Read-only git query (repeatable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	var queries []search.Query
	for _, p := range texts {
		queries = append(queries, search.Query{Type: "text", Pattern: p, OutputMode: *outputMode})
	}
	for _, p := range regexes {
		queries = append(queries, search.Query{Type: "regex", Pattern: p, OutputMode: *outputMode})
	}
	for _, p := range globs {
		queries = append(queries, search.Query{Type: "glob", Pattern: p})
	}
	for _, p := range fuzzies {
		queries = append(queries, search.Query{Type: "fuzzy", Pattern: p})
	}
	for _, p := range gits {
		queries = append(queries, search.Query{Type: "git", Pattern: p})
	}
	// Allow bare positional args as literal text queries.
	for _, pos := range fs.Args() {
		queries = append(queries, search.Query{Type: "text", Pattern: pos, OutputMode: *outputMode})
	}

	cwd := *cwdFlag
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	res := search.Run(context.Background(), search.Input{
		Cwd:      cwd,
		Queries:  queries,
		MaxChars: *maxChars,
	}, cwd)
	fmt.Println(res.Text)
	if res.IsError {
		return 1
	}
	return 0
}

func cmdEdit(args []string) int {
	fs := flag.NewFlagSet("edit", flag.ContinueOnError)
	cwdFlag := fs.String("cwd", "", "Workspace directory (default: current working directory)")
	dryRun := fs.Bool("dry-run", false, "Validate edits without writing to disk")
	bestEffort := fs.Bool("best-effort", false, "Commit valid files even if others fail")
	verifyCmd := fs.String("verify", "", "Optional verification command to run after edits")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 16*1024*1024))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading stdin: %v\n", err)
		return 1
	}
	cwd := *cwdFlag
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	trimmed := strings.TrimSpace(string(raw))
	var input edit.Input
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &input); err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing JSON payload: %v\n", err)
			return 2
		}
	} else {
		input.EditsRaw = json.RawMessage(trimmed)
	}
	if input.Cwd == "" {
		input.Cwd = cwd
	}
	if *dryRun {
		input.DryRun = true
	}
	if *bestEffort {
		input.BestEffort = true
	}
	if *verifyCmd != "" {
		vRaw, _ := json.Marshal(*verifyCmd)
		input.VerifyRaw = vRaw
	}

	res := edit.Run(context.Background(), input, cwd)
	fmt.Println(res.Text)
	if res.IsError {
		return 1
	}
	return 0
}
