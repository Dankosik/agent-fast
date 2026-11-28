package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Dankosik/agent-fast/internal/mcp"
)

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
	fmt.Fprintf(&b, "%d. **Read the `SessionStart` snapshot first**: Check the injected `[Workspace Snapshot (at session start)]` (branch `@sha`, VCS op/conflicts/stashes/jj, base diffstat, worktrees, `codegraph` state, toolchains/gates, `docs:`/handoff pointers, `tree:`, multi-root `also:`) before running `ls`, `git status`, `wt list`, or `codegraph status`.\n", step)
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
