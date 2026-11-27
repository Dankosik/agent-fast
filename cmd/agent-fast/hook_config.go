package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Dankosik/agent-fast/internal/snapshot"
)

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
