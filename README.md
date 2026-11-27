<h1 align="center">agent-fast</h1>

<p align="center">
  <strong>Zero-dependency Go binary for fast cross-agent <code>SessionStart</code> snapshots and minimal batched MCP tools.</strong>
</p>

<p align="center">
  <a href="https://github.com/Dankosik/agent-fast/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/Dankosik/agent-fast/actions/workflows/ci.yml/badge.svg"></a>
  <img alt="Go >= 1.24" src="https://img.shields.io/badge/go-%3E%3D1.24-00ADD8">
  <img alt="Dependencies 0" src="https://img.shields.io/badge/dependencies-0-brightgreen">
  <img alt="License MIT" src="https://img.shields.io/badge/license-MIT-blue">
</p>

---

## Why `agent-fast`?

If you already use a CLI toolkit like [`agent-ready`](https://github.com/Dankosik/agent-ready) (`rtk` for output compression, `codegraph` / `ast-grep` / `gopls` for code intelligence), most all-in-one MCP accelerators overlap with tools you already have — or fight native tools in Claude Code and Codex CLI.

`agent-fast` focuses strictly on the **two remaining latency bottlenecks** in one tiny (~3.4 MB) static Go binary with **zero external dependencies**:

1. **Cross-agent `SessionStart` workspace snapshot (`agent-fast snapshot`)** — runs once at session start (~35 ms mean, `≤ 1.5 KB` UTF-8) and injects a cache-friendly repository snapshot (git branch, dirty status, last 3 commits, 2-level tree, detected manifests/scripts, and `.codegraph/` index presence) into **Claude Code, Codex CLI, Google Antigravity, and Cursor**. Eliminates 1–3 cold-start exploration turns without touching any tools.
2. **Minimal 2-tool Stdio MCP server for Antigravity (`agent-fast mcp`)** — exposes only **`batch_search`** (up to 20 concurrent `text`/`regex`/`glob`/`fuzzy`/read-only `git` queries) and **`apply_edits`** (atomic or `bestEffort` multi-file/multi-hunk edits + inline `verify`). Both schemas stay under `1,280 B` (`eager: true`) and all responses stay `≤ 8.8 KB` UTF-8 (zero disk spills), amortizing Antigravity's per-call serial remote safety checks while leaving single commands to `rtk` and structural queries to `codegraph`.

### What stays native (by design)

| Capability | Handled by | Why |
| :--- | :--- | :--- |
| Compressing shell / build / test logs | [`rtk`](https://github.com/rtk-ai/rtk) | Transparent across single commands and all agents; no MCP schema overhead |
| Symbol / call-graph / AST navigation | [`codegraph`](https://github.com/colbymchenry/codegraph), `ast-grep`, LSP (`gopls`, Claude Code LSP) | Real AST/LSP semantics instead of regex outlines |
| Fast ranged file reads | Native `read_file` / `Read` | Already locally allowlisted and fast |
| Multi-file edits in Claude Code / Codex | Native `Edit` / `apply_patch` | Preserves native diffs, staleness checks, and model post-training |

---

## Install

Requires **Go >= 1.24** (zero third-party modules):

```bash
go install github.com/Dankosik/agent-fast/cmd/agent-fast@latest
```

Or build from source:

```bash
git clone https://github.com/Dankosik/agent-fast.git
cd agent-fast
make check     # go vet + go test -race
make install   # installs ~/.local/bin/agent-fast
```

---

## Setup per Agent

### Claude Code / Codex CLI / Cursor (`SessionStart` snapshot only — no MCP needed)

Generate the exact `SessionStart` hook JSON for your agent:

```bash
agent-fast hook-config --agent claude   # merge into ~/.claude/settings.json
agent-fast hook-config --agent codex    # merge into ~/.codex/hooks.json
agent-fast hook-config --agent cursor   # merge into ~/.cursor/hooks.json
```

`snapshot` always fails open (`{}` with exit code `0`) on timeouts, unreadable directories, `$HOME` / `/`, or malformed stdin — and returns immediately on complete JSON stdin even if a host keeps stdin open without EOF.

### Google Antigravity (`SessionStart` snapshot + 2 eager MCP tools)

Install the lightweight Antigravity plugin (`plugin.json`, `mcp_config.json`, `hooks.json`, and concise `rules/AGENTS.md` tailored for `agent-ready`):

```bash
agent-fast install-plugin --bin ~/.local/bin/agent-fast
agy plugin validate --strict ~/.gemini/config/plugins/agent-fast
```

Start a new Antigravity session to activate the hook and eager MCP tools.

---

## CLI Usage

```bash
# Inspect the workspace snapshot for the current repository
agent-fast snapshot --agent plain --cwd .

# Run concurrent searches from the CLI (useful for scripts & subagents)
agent-fast search --cwd . --text "SessionStart" --glob "**/*.go" --git "status --short"

# Apply atomic multi-file JSON edits from stdin with inline verification
agent-fast edit --cwd . --dry-run --verify "go test ./..." < edits.json

# Start the Stdio MCP server (supports NDJSON & Content-Length framing)
agent-fast mcp --tools batch_search,apply_edits --schema-compat standard
```

---

## Benchmarks

Measured with `hyperfine --warmup 3` on Apple Silicon (`darwin/arm64`) for a live `SessionStart` hook invocation on this repository:

| Implementation | Mean ± σ | Min … Max |
| :--- | ---: | ---: |
| **`agent-fast snapshot` (Go static binary)** | **35.2 ms ± 5.6 ms** | 28.4 ms … 70.7 ms |
| Node.js `session-start.mjs` baseline | 117.7 ms ± 29.1 ms | 77.9 ms … 180.3 ms |

---

## Safety & Reliability

- **Strict read-only `git` in `batch_search`**: runs `git` directly (never `sh -c`) with an explicit allowlist of read-only subcommands (`status`, `diff`, `log`, `show`, `branch`, `rev-parse`, `ls-files`, `blame`, `shortlog`, `describe`, `tag`, `remote`) and blocks mutating or config-injection flags (`-c`, `--ext-diff`, `branch -D`, `tag <name>`, etc.).
- **Safe `apply_edits`**: rejects binary, UTF-16, and invalid UTF-8 files; preserves UTF-8 BOM, CRLF/LF line endings, file permissions, and symlinks; writes atomically via same-directory temp file + rename with full rollback on failure (or per-file commits under `bestEffort: true`); returns closest-line hints on drifted targets.
- **No silent `$HOME`/`/` scans**: refuses to scan broad system/home directories unless explicitly requested.

## Acknowledgements

Inspired by the empirical Antigravity latency analysis and batching concepts explored in [`INK-Q/agy-fast`](https://github.com/INK-Q/agy-fast) (MIT), re-architected from scratch in pure Go as a minimal cross-agent binary designed to pair with [`Dankosik/agent-ready`](https://github.com/Dankosik/agent-ready).

## License

[MIT](LICENSE)
