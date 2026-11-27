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
var Version = "0.2.0-dev"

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
	fmt.Print(`agent-fast — Fast cross-agent SessionStart/SubagentStart snapshot + minimal batch MCP for Antigravity

Usage:
  agent-fast snapshot [--agent auto|agy|claude|codex|cursor|opencode|qwen|plain] [--cwd dir] [--max-bytes 1500] [--compact]
      Run as a SessionStart/SubagentStart hook (reads stdin JSON non-blockingly, always fails open).

  agent-fast mcp [--tools batch_search,apply_edits] [--schema-compat standard|minimal]
      Start the zero-dependency Stdio MCP server (<=8.8KB inline cap).

  agent-fast search [--cwd dir] [--text pat] [--regex pat] [--glob pat] [--fuzzy pat] [--git cmd]
      Run one or more search queries concurrently from the CLI.

  agent-fast edit [--cwd dir] [--dry-run] [--best-effort] [--verify cmd]
      Apply atomic/bestEffort multi-file JSON edits read from stdin.

  agent-fast hook-config [--agent agy|claude|codex|cursor|opencode|qwen] [--bin path] [--subagent]
      Print a ready-to-merge hook JSON snippet (or zero-dep ESM plugin for opencode).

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
	agentRaw := fs.String("agent", "auto", "Target agent format: auto|agy|claude|codex|cursor|opencode|qwen|plain")
	cwdFlag := fs.String("cwd", "", "Workspace directory override")
	maxBytes := fs.Int("max-bytes", budget.DefaultSnapshotMaxBytes, "Maximum UTF-8 bytes")
	compactFlag := fs.Bool("compact", false, "Emit compact subagent snapshot (default 500 B, 1-level tree)")
	if err := fs.Parse(args); err != nil {
		// Fail open for hook safety unless explicitly asking for help.
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stderr, "Usage: agent-fast snapshot [--agent auto|agy|claude|codex|cursor|opencode|qwen|plain] [--cwd dir] [--max-bytes 1500] [--compact]")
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
	if maxBytesSet && *maxBytes > 0 {
		opts.MaxBytes = *maxBytes
	}

	fallbackCwd := strings.TrimSpace(*cwdFlag)
	if fallbackCwd == "" && stdin == nil {
		fallbackCwd, _ = os.Getwd()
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
	return runHookConfig(args, os.Stdout, os.Stderr)
}

func runHookConfig(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hook-config", flag.ContinueOnError)
	fs.SetOutput(stderr)
	agentRaw := fs.String("agent", "claude", "Target agent: agy|claude|codex|cursor|opencode|qwen")
	binFlag := fs.String("bin", "", "Path to agent-fast binary (default: current executable)")
	subagentOnly := fs.Bool("subagent", false, "Emit SubagentStart/subagentStart compact hook only (claude, cursor, qwen)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	agentFmt, ok := snapshot.ParseAgentFormat(*agentRaw)
	if !ok || agentFmt == snapshot.AgentAuto || agentFmt == snapshot.AgentPlain {
		fmt.Fprintf(stderr, "Error: --agent must be one of: agy, claude, codex, cursor, opencode, qwen\n")
		return 2
	}
	binPath := resolveBinaryPath(*binFlag)

	if *subagentOnly {
		switch agentFmt {
		case snapshot.AgentCodex:
			fmt.Fprintf(stderr, "Error: --subagent is intentionally unsupported for codex (Codex subagents share the parent's SessionStart prefix cache; use SessionStart only)\n")
			return 2
		case snapshot.AgentAgy:
			fmt.Fprintf(stderr, "Error: --subagent is not used for agy (Antigravity uses SessionStart)\n")
			return 2
		case snapshot.AgentOpenCode:
			fmt.Fprintf(stderr, "Error: --subagent is not used for opencode (the OpenCode plugin caches snapshots per session/directory automatically)\n")
			return 2
		}
	}

	if agentFmt == snapshot.AgentOpenCode {
		fmt.Fprint(stdout, renderOpenCodePlugin(binPath))
		return 0
	}

	var snippet any
	switch agentFmt {
	case snapshot.AgentAgy:
		snippet = map[string]any{
			"agent-fast-snapshot": map[string]any{
				"enabled": true,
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
		hooksMap := map[string]any{
			"SubagentStart": []map[string]any{
				{
					"matcher": "",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": fmt.Sprintf("%q snapshot --agent claude --compact", binPath),
							"timeout": 3,
						},
					},
				},
			},
		}
		if !*subagentOnly {
			hooksMap["SessionStart"] = []map[string]any{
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
			}
		}
		snippet = map[string]any{
			"hooks": hooksMap,
		}
	case snapshot.AgentCodex:
		// Intentionally SessionStart ONLY (no --compact SubagentStart) to preserve
		// Codex's parent->subagent prompt-cache prefix sharing.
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
		hooksMap := map[string]any{
			"subagentStart": []map[string]any{
				{
					"command": fmt.Sprintf("%q snapshot --agent cursor --compact", binPath),
				},
			},
		}
		if !*subagentOnly {
			hooksMap["sessionStart"] = []map[string]any{
				{
					"command": fmt.Sprintf("%q snapshot --agent cursor", binPath),
				},
			}
		}
		snippet = map[string]any{
			"version": 1,
			"hooks":   hooksMap,
		}
	case snapshot.AgentQwen:
		// Qwen Code v0.21.2+ ~/.qwen/settings.json hook schema uses timeout in milliseconds.
		hooksMap := map[string]any{
			"SubagentStart": []map[string]any{
				{
					"matcher": "",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": fmt.Sprintf("%q snapshot --agent qwen --compact", binPath),
							"timeout": 5000,
						},
					},
				},
			},
		}
		if !*subagentOnly {
			hooksMap["SessionStart"] = []map[string]any{
				{
					"matcher": "",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": fmt.Sprintf("%q snapshot --agent qwen", binPath),
							"timeout": 5000,
						},
					},
				},
			}
		}
		snippet = map[string]any{
			"hooks": hooksMap,
		}
	}

	out, _ := json.MarshalIndent(snippet, "", "  ")
	fmt.Fprintln(stdout, string(out))
	return 0
}

func renderOpenCodePlugin(binPath string) string {
	binLiteral, _ := json.Marshal(binPath)
	return fmt.Sprintf(`// agent-fast-snapshot.mjs — Drop into ~/.config/opencode/plugins/
// Zero-dependency OpenCode v1/v2 plugin that injects an agent-fast workspace
// snapshot once per session/directory (cached for prompt-cache stability) and
// fails open on any error or timeout.
import { execFileSync } from "node:child_process";

const BIN = %s;
const TIMEOUT_MS = 1000;
const MAX_CACHE_ENTRIES = 64;

const snapshotCache = new Map();

function getSnapshot(sessionID, dir) {
  const cwd = typeof dir === "string" ? dir.trim() : "";
  if (!cwd) return "";
  const key = `+"`${sessionID || \"default\"}\\0${cwd}`"+`;
  if (snapshotCache.has(key)) return snapshotCache.get(key);

  let text = "";
  try {
    text = String(
      execFileSync(BIN, ["snapshot", "--agent", "opencode", "--cwd", cwd], {
        encoding: "utf8",
        timeout: TIMEOUT_MS,
        stdio: ["ignore", "pipe", "ignore"],
        windowsHide: true,
      }) ?? ""
    ).trim();
  } catch {
    text = "";
  }

  if (snapshotCache.size >= MAX_CACHE_ENTRIES) {
    const oldest = snapshotCache.keys().next().value;
    if (oldest !== undefined) snapshotCache.delete(oldest);
  }
  snapshotCache.set(key, text);
  return text;
}

function appendSystemText(system, text) {
  if (!Array.isArray(system) || !text) return;
  if (system.length > 0 && typeof system[0] === "object" && system[0] !== null) {
    system.push({ type: "text", text });
    return;
  }
  system.push(text);
}

const AgentFastSnapshotPlugin = {
  id: "agent-fast-snapshot",

  // OpenCode v2 entrypoint (dual-shape compatible with OpenCode v2.2.7+).
  async setup(ctx) {
    if (!ctx?.session?.hook) return;
    await ctx.session.hook("context", async (event, output) => {
      const targetSystem = Array.isArray(output?.system)
        ? output.system
        : event?.system;
      if (!Array.isArray(targetSystem)) return;
      let dir = "";
      try {
        if (event?.sessionID && ctx.session?.get) {
          const info = await ctx.session.get({ sessionID: event.sessionID });
          const s = info?.data ?? info;
          dir = s?.directory || s?.worktree || s?.location?.directory || "";
        }
      } catch {
        dir = "";
      }
      if (!dir) {
        dir =
          (typeof ctx.location === "string"
            ? ctx.location
            : ctx.location?.directory) ||
          ctx.directory ||
          ctx.worktree ||
          process.cwd();
      }
      const snap = getSnapshot(event?.sessionID, dir);
      appendSystemText(targetSystem, snap);
    });
  },

  // OpenCode v1 entrypoint (dual-shape compatibility).
  async server(input) {
    const baseDir = input?.directory || input?.worktree || process.cwd();
    return {
      "experimental.chat.system.transform": async (hookInput, output) => {
        if (!output || !Array.isArray(output.system)) return;
        const snap = getSnapshot(hookInput?.sessionID, baseDir);
        if (!snap) return;
        output.system.push(snap);
      },
    };
  },
};

export default AgentFastSnapshotPlugin;
export { AgentFastSnapshotPlugin };
`, string(binLiteral))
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
			"enabled": true,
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
	b.WriteString("Use `agent-fast_fast` MCP tools to eliminate serial edit/search latency and >10 KB shell disk spills (all responses stay <=8.8 KB inline), while keeping `codegraph`, `rtk`, `ast-grep`, and built-in `read_file` for what they do best:\n\n")
	b.WriteString("| Task | Preferred Tool |\n| :--- | :--- |\n")
	b.WriteString("| Structural code questions when snapshot shows `codegraph: ready` | `codegraph_explore` or `codegraph explore` (from `agent-ready`) |\n")
	b.WriteString("| Read files or known line ranges | Built-in `read_file` (O(1) parallel, ~7 ms, 46 KB inline) |\n")
	if has["batch_search"] {
		b.WriteString("| >=2 searches (`rg`/glob/fuzzy/read-only `git`), OR any `rg` / `git diff` / `git show` risking >10 KB spill | `batch_search` (up to 20 concurrent queries, <=8.8 KB inline, stat-first `git diff`/`show` compaction) |\n")
	}
	if has["apply_edits"] {
		b.WriteString("| >=2 `edit_file` calls, >=2 `write_file` calls, multi-hunk edits, OR `edit + verify` | `apply_edits` (avoids 2.0-2.7s/call serial tax + verify turn; `bestEffort: true` for >=3 files) |\n")
	}
	b.WriteString("| Single shell commands, AST rewrites, JSON/YAML, security checks | Built-in `run_command` via `rtk` (`ast-grep`, `jq`, `yq`, `gopls`, etc.) |\n\n")
	b.WriteString("## Guidelines\n\n")

	step := 1
	fmt.Fprintf(&b, "%d. **Read the `SessionStart` snapshot first**: Check the injected `[Workspace Snapshot]` (branch `@sha`, base diffstat, worktrees, `codegraph` state, toolchains, `docs:`, `tree:`, multi-root `also:`) before running `ls`, `git status`, `wt list`, or `codegraph status`.\n", step)
	step++
	fmt.Fprintf(&b, "%d. **Pass explicit `cwd` and `toolSummary`**: Always pass absolute `cwd` (especially on Desktop 2.0) and include the host-required `toolSummary` on eager `mcp_agent-fast_fast_*` calls.\n", step)
	step++
	if has["batch_search"] {
		fmt.Fprintf(&b, "%d. **Use `batch_search` for >=2 searches or spill-prone `rg`/`git diff`/`git show`**: Pack multiple patterns/repos via per-query `path` into ONE call (<=8.8 KB inline, stat-first diff compaction); start broad scans with `outputMode: \"files_with_matches\"` or `\"count\"`; read-only `git` includes `worktree list`, `stash list`/`show`, `ls-tree`, and `merge-base`.\n", step)
		step++
	}
	if has["apply_edits"] {
		fmt.Fprintf(&b, "%d. **Use `apply_edits` for >=2 `edit_file`/`write_file` calls or `edit + verify`**: Combine multi-file/multi-hunk edits + a fast inline `verify` (<45s, e.g. targeted `go test` / `tsc --noEmit` / `cargo check`) into ONE call (`create` XOR `hunks`; `bestEffort: true` for >=3 files; `verify` inherits enriched user `PATH`).\n", step)
		step++
	}
	fmt.Fprintf(&b, "%d. **Delegate cleanly to subagents**: Pass resolved repo root, git branch, base SHA, worktree path, target files, and already-gathered findings in subagent/swarm briefs so workers do not repeat cold-start orientation or duplicate reads.\n", step)
	return b.String()
}
