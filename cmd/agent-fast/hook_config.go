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
	agentRaw := fs.String("agent", "claude", "Target agent: agy|claude|codex|cursor|gemini|opencode|qwen")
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
		fmt.Fprintf(stderr, "Error: --agent must be one of: agy, claude, codex, cursor, gemini, opencode, qwen\n")
		return 2
	}
	binPath := resolveBinaryPath(*binFlag)

	if *subagentOnly {
		switch agentFmt {
		case snapshot.AgentCodex:
			fmt.Fprintf(stderr, "Error: --subagent is intentionally unsupported for codex (Codex subagents share a ~40K sibling-to-sibling prefix cache across parallel/sequential spawns; use SessionStart only)\n")
			return 2
		case snapshot.AgentAgy:
			fmt.Fprintf(stderr, "Error: --subagent is not used for agy (Antigravity uses SessionStart)\n")
			return 2
		case snapshot.AgentGemini:
			fmt.Fprintf(stderr, "Error: --subagent is not used for gemini (Gemini CLI uses SessionStart)\n")
			return 2
		case snapshot.AgentOpenCode:
			fmt.Fprintf(stderr, "Error: --subagent is not used for opencode (the OpenCode plugin caches snapshots per session automatically)\n")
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
					"matcher": "startup|clear|compact",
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
		// Intentionally SessionStart ONLY (no --compact SubagentStart): Codex subagents
		// share a ~40K-token sibling-to-sibling prompt prefix cache (98.6-99.8% hit rate
		// across spawns #2..N); injecting a dynamic SubagentStart snapshot would bust it.
		// Note: Codex enforces a Trust Gate via [hooks.state] in ~/.codex/config.toml;
		// approve the new hook once in the Codex TUI so it also runs in `codex exec`.
		snippet = map[string]any{
			"hooks": map[string]any{
				"SessionStart": []map[string]any{
					{
						"matcher": "startup|clear|compact",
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
	case snapshot.AgentGemini:
		// Gemini CLI ~/.gemini/settings.json SessionStart hook schema uses timeout in milliseconds
		// and trigger matcher "startup|clear" (omitting "resume" to preserve prompt caches).
		snippet = map[string]any{
			"hooks": map[string]any{
				"SessionStart": []map[string]any{
					{
						"matcher": "startup|clear",
						"hooks": []map[string]any{
							{
								"type":    "command",
								"command": fmt.Sprintf("%q snapshot --agent gemini", binPath),
								"timeout": 5000,
							},
						},
					},
				},
			},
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
					"matcher": "startup|clear|compact",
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
	return fmt.Sprintf(`// agent-fast-snapshot.js — Drop into ~/.config/opencode/plugins/
// Zero-dependency OpenCode v1/v2 plugin (.js — required by OpenCode v2.2.7+
// plugin directory discovery, which scans .ts and .js only) that injects an
// agent-fast workspace snapshot once per session (LRU-cached strictly by
// sessionID for prompt-cache stability, invalidated on compaction) and fails
// open on any error or timeout.
import { execFile } from "node:child_process";

const BIN = %s;
const TIMEOUT_MS = 2500;
const MAX_CACHE_ENTRIES = 512;

const snapshotCache = new Map();
const inFlight = new Map();
const sessionEpoch = new Map();

function invalidateSession(sessionID) {
  const sid = typeof sessionID === "string" ? sessionID.trim() : "";
  if (!sid) return;
  snapshotCache.delete(sid);
  inFlight.delete(sid);
  sessionEpoch.set(sid, (sessionEpoch.get(sid) || 0) + 1);
  if (sessionEpoch.size > MAX_CACHE_ENTRIES * 2) {
    const oldest = sessionEpoch.keys().next().value;
    if (oldest !== undefined) sessionEpoch.delete(oldest);
  }
}

function cacheGet(key) {
  if (!snapshotCache.has(key)) return undefined;
  const val = snapshotCache.get(key);
  // Refresh LRU recency so active sessions are not evicted in long-lived daemons.
  snapshotCache.delete(key);
  snapshotCache.set(key, val);
  return val;
}

function cacheSet(key, val) {
  if (snapshotCache.has(key)) {
    snapshotCache.delete(key);
  } else if (snapshotCache.size >= MAX_CACHE_ENTRIES) {
    const oldest = snapshotCache.keys().next().value;
    if (oldest !== undefined) snapshotCache.delete(oldest);
  }
  snapshotCache.set(key, val);
}

function runSnapshot(cwd, postCompact = false) {
  const args = ["snapshot", "--agent", "opencode", "--cwd", cwd];
  if (postCompact) args.push("--post-compact");
  return new Promise((resolve) => {
    execFile(
      BIN,
      args,
      {
        encoding: "utf8",
        timeout: TIMEOUT_MS,
        windowsHide: true,
      },
      (error, stdout) => {
        if (error) return resolve("");
        resolve(String(stdout ?? "").trim());
      }
    );
  });
}

async function getSnapshot(sessionID, resolveDir) {
  const sid = typeof sessionID === "string" ? sessionID.trim() : "";
  if (sid) {
    const cached = cacheGet(sid);
    if (cached !== undefined) return cached;
    if (inFlight.has(sid)) return inFlight.get(sid);

    const epoch = sessionEpoch.get(sid) || 0;
    const pending = (async () => {
      let cwd = "";
      try {
        const dir = typeof resolveDir === "function" ? await resolveDir() : resolveDir;
        cwd = typeof dir === "string" ? dir.trim() : "";
      } catch {
        cwd = "";
      }
      if (!cwd) return "";
      const text = await runSnapshot(cwd);
      if ((sessionEpoch.get(sid) || 0) === epoch) {
        cacheSet(sid, text);
      }
      return text;
    })()
      .catch(() => {
        if ((sessionEpoch.get(sid) || 0) === epoch) {
          cacheSet(sid, "");
        }
        return "";
      })
      .finally(() => {
        if (inFlight.get(sid) === pending) {
          inFlight.delete(sid);
        }
      });

    inFlight.set(sid, pending);
    return pending;
  }

  let cwd = "";
  try {
    const dir = typeof resolveDir === "function" ? await resolveDir() : resolveDir;
    cwd = typeof dir === "string" ? dir.trim() : "";
  } catch {
    cwd = "";
  }
  if (!cwd) return "";

  const key = `+"`dir:${cwd}`"+`;
  const cached = cacheGet(key);
  if (cached !== undefined) return cached;
  if (inFlight.has(key)) return inFlight.get(key);

  const pending = runSnapshot(cwd)
    .then((text) => {
      cacheSet(key, text);
      return text;
    })
    .catch(() => {
      cacheSet(key, "");
      return "";
    })
    .finally(() => {
      if (inFlight.get(key) === pending) {
        inFlight.delete(key);
      }
    });

  inFlight.set(key, pending);
  return pending;
}

function appendSystemText(system, text) {
  if (!Array.isArray(system) || !text) return;
  if (system.length > 0 && typeof system[0] === "string") {
    system.push(text);
    return;
  }
  system.push({ type: "text", text });
}

const AgentFastSnapshotPlugin = {
  id: "agent-fast-snapshot",

  // OpenCode v2 entrypoint (compatible with OpenCode v2.2.7+).
  async setup(ctx) {
    if (!ctx?.session?.hook) return;
    const resolveSessionDir = async (sessionID) => {
      let dir = "";
      try {
        if (sessionID && ctx.session?.get) {
          const info = await ctx.session.get({ sessionID });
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
      return dir;
    };

    await ctx.session.hook("context", async (event, output) => {
      const targetSystem = Array.isArray(output?.system)
        ? output.system
        : event?.system;
      if (!Array.isArray(targetSystem)) return;

      const snap = await getSnapshot(event?.sessionID, () =>
        resolveSessionDir(event?.sessionID)
      );
      appendSystemText(targetSystem, snap);
    });

    try {
      await ctx.session.hook("compaction", async (event, output) => {
        invalidateSession(event?.sessionID);
        if (Array.isArray(output?.context)) {
          const dir = await resolveSessionDir(event?.sessionID);
          if (dir) {
            const snap = await runSnapshot(dir, true);
            if (snap) output.context.push(snap);
          }
        }
      });
    } catch {
      // Fail open on OpenCode versions that do not expose a compaction hook.
    }
  },

  // OpenCode v1 entrypoint (dual-shape compatibility).
  async server(input) {
    const baseDir = input?.directory || input?.worktree || process.cwd();
    return {
      "experimental.chat.system.transform": async (hookInput, output) => {
        if (!output || !Array.isArray(output.system)) return;
        const snap = await getSnapshot(hookInput?.sessionID, baseDir);
        if (!snap) return;
        output.system.push(snap);
      },
      "experimental.session.compacting": async (hookInput, output) => {
        invalidateSession(hookInput?.sessionID);
        if (Array.isArray(output?.context) && baseDir) {
          const snap = await runSnapshot(baseDir, true);
          if (snap) output.context.push(snap);
        }
      },
    };
  },
};

export default AgentFastSnapshotPlugin;
export { AgentFastSnapshotPlugin };
`, string(binLiteral))
}
