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
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/edit"
	"github.com/Dankosik/agent-fast/internal/mcp"
	"github.com/Dankosik/agent-fast/internal/search"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

// Version is set at build time via -ldflags "-X main.Version=vX.Y.Z".
var Version = "0.1.0-dev"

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
	fmt.Print(`agent-fast — Fast cross-agent SessionStart snapshot + minimal batch MCP for Antigravity

Usage:
  agent-fast snapshot [--agent auto|agy|claude|codex|cursor|plain] [--cwd dir] [--max-bytes 1500]
      Run as a SessionStart hook (reads stdin JSON non-blockingly, always fails open with {}).

  agent-fast mcp [--tools batch_search,apply_edits] [--schema-compat standard|minimal]
      Start the zero-dependency Stdio MCP server (<=8.8KB inline cap).

  agent-fast search [--cwd dir] [--text pat] [--regex pat] [--glob pat] [--fuzzy pat] [--git cmd]
      Run one or more search queries concurrently from the CLI.

  agent-fast edit [--cwd dir] [--dry-run] [--best-effort] [--verify cmd]
      Apply atomic/bestEffort multi-file JSON edits read from stdin.

  agent-fast hook-config [--agent agy|claude|codex|cursor] [--bin path]
      Print a ready-to-paste SessionStart hook configuration snippet.

  agent-fast install-plugin [--target dir] [--bin path] [--tools batch_search,apply_edits]
      Install the lightweight Antigravity plugin (default: ~/.gemini/config/plugins/agent-fast).

  agent-fast version
      Print binary version.
`)
}

func cmdSnapshot(args []string) int {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	agentRaw := fs.String("agent", "auto", "Target agent format: auto|agy|claude|codex|cursor|plain")
	cwdFlag := fs.String("cwd", "", "Workspace directory override")
	maxBytes := fs.Int("max-bytes", budget.DefaultSnapshotMaxBytes, "Maximum UTF-8 bytes")
	if err := fs.Parse(args); err != nil {
		// Fail open for hook safety unless explicitly asking for help.
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "Usage: agent-fast snapshot [--agent auto|agy|claude|codex|cursor|plain] [--cwd dir] [--max-bytes 1500]")
			return 0
		}
		fmt.Print("{}\n")
		return 0
	}

	agentFmt, ok := snapshot.ParseAgentFormat(*agentRaw)
	if !ok {
		fmt.Print("{}\n")
		return 0
	}

	opts := snapshot.DefaultOptions()
	if *maxBytes > 0 {
		opts.MaxBytes = *maxBytes
	}

	var stdinReader io.Reader
	if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) == 0 {
		stdinReader = os.Stdin
	}

	fallbackCwd := strings.TrimSpace(*cwdFlag)
	if fallbackCwd == "" && stdinReader == nil {
		fallbackCwd, _ = os.Getwd()
	}

	out := snapshot.RunHook(context.Background(), stdinReader, agentFmt, fallbackCwd, opts)
	fmt.Print(out)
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

func resolveBinaryPath(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			return resolved
		}
		return exe
	}
	return "agent-fast"
}

func cmdHookConfig(args []string) int {
	fs := flag.NewFlagSet("hook-config", flag.ContinueOnError)
	agentRaw := fs.String("agent", "claude", "Target agent: agy|claude|codex|cursor")
	binFlag := fs.String("bin", "", "Path to agent-fast binary (default: current executable)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	agentFmt, ok := snapshot.ParseAgentFormat(*agentRaw)
	if !ok || agentFmt == snapshot.AgentAuto || agentFmt == snapshot.AgentPlain {
		fmt.Fprintf(os.Stderr, "Error: --agent must be one of: agy, claude, codex, cursor\n")
		return 2
	}
	binPath := resolveBinaryPath(*binFlag)

	var snippet any
	switch agentFmt {
	case snapshot.AgentAgy:
		snippet = map[string]any{
			"agent-fast-snapshot": map[string]any{
				"SessionStart": []map[string]any{
					{
						"type":    "command",
						"command": fmt.Sprintf("%q snapshot --agent agy", binPath),
						"timeout": 3,
					},
				},
			},
		}
	case snapshot.AgentClaude:
		snippet = map[string]any{
			"hooks": map[string]any{
				"SessionStart": []map[string]any{
					{
						"matcher": "",
						"hooks": []map[string]any{
							{
								"type":    "command",
								"command": fmt.Sprintf("%q snapshot --agent claude", binPath),
								"timeout": 3,
							},
						},
					},
				},
			},
		}
	case snapshot.AgentCodex:
		snippet = map[string]any{
			"hooks": map[string]any{
				"SessionStart": []map[string]any{
					{
						"hooks": []map[string]any{
							{
								"type":    "command",
								"command": fmt.Sprintf("%q snapshot --agent codex", binPath),
								"timeout": 3,
							},
						},
					},
				},
			},
		}
	case snapshot.AgentCursor:
		snippet = map[string]any{
			"version": 1,
			"hooks": map[string]any{
				"sessionStart": []map[string]any{
					{
						"command": fmt.Sprintf("%q snapshot --agent cursor", binPath),
					},
				},
			},
		}
	}

	out, _ := json.MarshalIndent(snippet, "", "  ")
	fmt.Println(string(out))
	return 0
}

func cmdInstallPlugin(args []string) int {
	fs := flag.NewFlagSet("install-plugin", flag.ContinueOnError)
	targetFlag := fs.String("target", "", "Plugin directory (default: ~/.gemini/config/plugins/agent-fast)")
	binFlag := fs.String("bin", "", "Path to agent-fast binary (default: current executable)")
	toolsRaw := fs.String("tools", "", "Optional tool subset (default: batch_search,apply_edits)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	target := strings.TrimSpace(*targetFlag)
	if target == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving home directory: %v\n", err)
			return 1
		}
		target = filepath.Join(home, ".gemini", "config", "plugins", "agent-fast")
	}
	target, err := filepath.Abs(target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving target path: %v\n", err)
		return 1
	}

	selectedTools := mcp.AllTools
	if strings.TrimSpace(*toolsRaw) != "" {
		parsed, err := mcp.ParseToolsFilter(*toolsRaw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 2
		}
		selectedTools = parsed
	}

	binPath := resolveBinaryPath(*binFlag)
	if err := writePluginBundle(target, binPath, selectedTools); err != nil {
		fmt.Fprintf(os.Stderr, "Error installing plugin: %v\n", err)
		return 1
	}

	fmt.Printf("Installed Antigravity plugin to %s\n", target)
	fmt.Printf("  binary : %s\n", binPath)
	fmt.Printf("  tools  : %s (eager)\n", strings.Join(selectedTools, ", "))
	fmt.Printf("  hook   : SessionStart snapshot (<=1.5 KB)\n")
	fmt.Println("Start a new Antigravity session (or run 'agy plugin validate --strict') to activate.")
	return 0
}

func writePluginBundle(targetDir, binPath string, tools []string) error {
	rulesDir := filepath.Join(targetDir, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		return err
	}

	pluginJSON := map[string]any{
		"name":        "agent-fast",
		"displayName": "agent-fast",
		"version":     strings.TrimPrefix(Version, "v"),
		"description": "Fast Go SessionStart workspace snapshot and batched search/edit MCP tools designed to complement agent-ready, rtk, and codegraph.",
		"author": map[string]string{
			"name": "Dankosik",
			"url":  "https://github.com/Dankosik",
		},
		"repository": "https://github.com/Dankosik/agent-fast",
		"license":    "MIT",
	}

	mcpArgs := []string{"mcp"}
	if len(tools) > 0 && len(tools) < len(mcp.AllTools) {
		mcpArgs = append(mcpArgs, "--tools", strings.Join(tools, ","))
	}
	eagerMap := make(map[string]any, len(tools))
	for _, t := range tools {
		eagerMap[t] = map[string]bool{"eager": true}
	}
	mcpJSON := map[string]any{
		"mcpServers": map[string]any{
			"fast": map[string]any{
				"command": binPath,
				"args":    mcpArgs,
				"tools":   eagerMap,
			},
		},
	}

	hooksJSON := map[string]any{
		"agent-fast-snapshot": map[string]any{
			"SessionStart": []map[string]any{
				{
					"type":    "command",
					"command": fmt.Sprintf("%q snapshot --agent agy", binPath),
					"timeout": 3,
				},
			},
		},
	}

	if err := writeJSONFile(filepath.Join(targetDir, "plugin.json"), pluginJSON); err != nil {
		return err
	}
	if err := writeJSONFile(filepath.Join(targetDir, "mcp_config.json"), mcpJSON); err != nil {
		return err
	}
	if err := writeJSONFile(filepath.Join(targetDir, "hooks.json"), hooksJSON); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(rulesDir, "AGENTS.md"), []byte(renderPluginRules(tools)), 0o644)
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

func renderPluginRules(tools []string) string {
	has := map[string]bool{}
	for _, t := range tools {
		has[t] = true
	}

	var b strings.Builder
	b.WriteString("# agent-fast Tool Routing (Antigravity + agent-ready)\n\n")
	b.WriteString("Use `agent-fast_fast` MCP tools to batch high-frequency operations in Antigravity (<=8.8 KB inline cap), while keeping `codegraph`, `rtk`, `ast-grep`, and built-in `read_file` for what they do best:\n\n")
	b.WriteString("| Task | Preferred Tool |\n| :--- | :--- |\n")
	b.WriteString("| Structural code questions when `.codegraph/` exists | `codegraph_explore` (from agent-ready) |\n")
	b.WriteString("| Read files or known line ranges | Built-in `read_file` (parallel, ~7 ms, 46 KB inline) |\n")
	if has["batch_search"] {
		b.WriteString("| Run >=2 text/regex/glob/fuzzy/read-only `git` queries | `batch_search` (1 call for up to 20 concurrent queries) |\n")
	}
	if has["apply_edits"] {
		b.WriteString("| Edit >=2 hunks/files in one turn, or edit + inline verify | `apply_edits` (`bestEffort: true` for >=3 files; optional `verify`) |\n")
	}
	b.WriteString("| Single shell checks, AST rewrites, JSON/YAML, security checks | Built-in `run_command` via `rtk` (`ast-grep`, `jq`, `yq`, `gopls`, etc.) |\n\n")
	b.WriteString("## Guidelines\n\n")
	b.WriteString("1. **Use the `SessionStart` snapshot first**: Check the injected `[Workspace Snapshot]` (branch, dirty files, recent commits, layout, scripts, `.codegraph/` status) before running `ls` or `git status`.\n")
	b.WriteString("2. **Pass explicit `cwd` and `toolSummary`**: Always pass absolute `cwd` (especially on Desktop 2.0) and include the host-required `toolSummary` on eager `mcp_agent-fast_fast_*` calls.\n")
	if has["batch_search"] {
		b.WriteString("3. **Pack searches into ONE `batch_search` call**: Combine multiple patterns/repos via per-query `path`; start broad scans with `outputMode: \"files_with_matches\"` or `\"count\"`.\n")
	}
	if has["apply_edits"] {
		b.WriteString("4. **Combine multi-file edits + fast verify in `apply_edits`**: Use `create` XOR `hunks`; pass `bestEffort: true` for >=3 files; keep `verify` fast (<45s, e.g., targeted `go test` / `tsc --noEmit`).\n")
	}
	b.WriteString("5. **Keep context lean**: Delegate broad noisy exploration and image/screenshot inspection to subagents so the main conversation stays compact and cache-warm.\n")
	return b.String()
}
