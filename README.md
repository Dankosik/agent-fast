<p align="center">
  <img src="https://raw.githubusercontent.com/Dankosik/agent-fast/main/.github/assets/logo.png" alt="agent-fast logo" width="160" />
</p>

<h1 align="center">agent-fast</h1>

<p align="center">
  <strong>Zero-dependency Go binary for fast cross-agent <code>SessionStart</code> / <code>SubagentStart</code> snapshots and minimal batched MCP tools.</strong>
</p>

<p align="center">
  <a href="https://github.com/Dankosik/agent-fast/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/Dankosik/agent-fast/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/Dankosik/agent-fast/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/Dankosik/agent-fast"></a>
  <img alt="Go >= 1.24" src="https://img.shields.io/badge/go-%3E%3D1.24-00ADD8">
  <img alt="Dependencies 0" src="https://img.shields.io/badge/dependencies-0-brightgreen">
  <a href="LICENSE"><img alt="License MIT" src="https://img.shields.io/badge/license-MIT-blue"></a>
</p>

<p align="center">
  <a href="#why-agent-fast">Why</a> ·
  <a href="#quick-start">Quick Start</a> ·
  <a href="#what-gets-injected">What Gets Injected</a> ·
  <a href="#setup-per-agent">Setup per Agent</a> ·
  <a href="#benchmarks">Benchmarks</a>
</p>

---

## Why `agent-fast`?

If you already use a CLI toolkit like [`agent-ready`](https://github.com/Dankosik/agent-ready) (`rtk` for output compression, `codegraph` / `ast-grep` / `gopls` for code intelligence), most all-in-one MCP accelerators overlap with tools you already have — or fight native tools in Claude Code and Codex CLI.

`agent-fast` focuses strictly on the **two remaining latency bottlenecks** in one tiny static Go binary with **zero external dependencies**:

1. **Cross-agent `SessionStart` & `SubagentStart` workspace snapshot (`agent-fast snapshot`)** — runs once at startup (~11–30 ms, `≤ 1.5 KB` UTF-8 full or `≤ 500 B` `--compact`) across **Claude Code, Codex CLI, Google Antigravity, Cursor, Gemini CLI, OpenCode, and Qwen Code**. Eliminates 1–3 cold-start orientation turns with 100% prompt-cache determinism (zero `time.Now()` / volatile relative ages), repo-metadata prompt-injection sanitization, and an explicit `(at session start)` / `(after compaction)` point-in-time header:
   - **Strict per-section budgets & deduplicated code-first `tree:`**: caps `header+git` (`≤ 520 B`, or `≤ 320 B` on Claude) and `meta+docs` (`≤ 380 B`), sorts regular code directories/files ahead of dotfiles (removing the redundant `dotdirs:` summary to reclaim tree budget for code directories), filters lockfiles and repo boilerplate (`*.lock`, `go.sum`, `LICENSE*`, `CHANGELOG.md`, `.gitignore`, `.env`, `.artifacts/`, `.sqlx/`, `*.tsbuildinfo`), deduplicates manifests, tool/gate configs, single-purpose `.github/`/`workflows`, `.agents/`/`skills`, `.claude/`/`plans`, `.devcontainer/`, and `docs:`/continuity dirs already surfaced above, and supports `--no-tree` for ultra-minimal snapshots.
   - **Zero-spawn `.git`/`.jj` inspection + operational VCS guardrails**: parses `.git` (dir or linked worktree), `commondir`, HEAD `@sha` (loose & `packed-refs`), active Git operations (`MERGING`, `REBASING N/M`, `CHERRY-PICKING`, `REVERTING`, `BISECTING`), merge conflict counts (prioritizing conflicted `UU`/`AA`/`DD` then tracked edits ahead of untracked files in `dirty:`), `stashes` count, uninitialized `.gitmodules` submodules, `.gitattributes` Git LFS markers, explicit `status timeout` fallback on slow filesystems, colocated/standalone Jujutsu (`.jj/`), `wt:` (with `< 0.5 ms` fast path for `>16` worktrees, `<repo>.` prefix trimming, and duplicate basename disambiguation), and base ref in pure Go; aggregates `dirty:` by top-level directory when `>6` files are modified (`>12` in `--post-compact` Artifact Trail mode); skips boilerplate PR/branch merge commits in `commits:` while keeping real HEAD `@sha`/timestamps; runs `rev-list` + `diff --shortstat` in parallel only on feature branches (`diff --shortstat` skipped in `--compact`).
   - **Explicit `codegraph` tri-state (0 spawns)**: compares `.codegraph/` / `.codegraph-wsl/` DB mtime against both HEAD commit timestamp and `.git/HEAD` mtime (`ready`, `stale`, `present (status unknown)`, `none in worktree (main repo indexed)`, or `none`; omitted in non-git dirs).
   - **Deep toolchain, quality-gate, continuity & polyglot discovery**: falls back to `gitRoot` for manifests (`Cargo.toml` workspaces up to 64 KB + crate name/`edition`/`rust-version`, `pyproject.toml` name/`uv`/`poetry`/`pdm`/`hatch`/`requires-python`/`.venv`/`pytest`/`ruff`/`mypy`/`pyright`, `pnpm`/`bun`/`yarn`/`npm` with parsed `pnpm-workspace.yaml` / `package.json` workspace members and prioritized canonical scripts, `go.work` module list, JVM/C++/Bazel/Ruby/Elixir/PHP/Swift, `Makefile` with 1-level `include` and multi-target rules, `justfile` recipes, `Taskfile.yml` tasks, `mise.toml` `[tasks]`/`[tools]`, `turbo`/`nx`, commit gates `lefthook`/`pre-commit`/`husky`, env/container hints `flake.nix`/`devbox`/`direnv`/`compose`/`devcontainer`, `.github/workflows/`), detects `docs/adr/`, `docs/decisions/`, `decisions/`, and session continuity/SDD pointers (`HANDOFF.md`, `claude-progress.txt`, `PROGRESS.md`, `.beads/`, `openspec/`, `.planning/`, `.specify/`, `.claude/plans/`), adds 1-level subdir language fallback for polyglot monorepos, and switches non-git multi-repo directories / `>50`-dir containers to dedicated 0-spawn pure-Go summaries.
   - **Host-aware delta, post-compaction refresh, zero-token `--export-env`, `CwdChanged` & cache-safe lifecycle**: `--agent claude` skips `git status` (and `git log` when no `.codegraph/` exists) on `SessionStart` since native `# gitStatus` covers startup, while `PostCompact` refreshes live Artifact Trail details; `--agent agy` omits `commits:` (skipping `git log` when `.codegraph/` is absent while keeping live `git status`/`dirty:`) and suppresses natively preloaded `AGENTS.md`/`GEMINI.md`; hides natively preloaded instruction files per host (`AGENTS.md` on Antigravity/Claude/Codex/Cursor/OpenCode/Qwen and Gemini fallback, `CLAUDE.md` on Claude and OpenCode fallback, `GEMINI.md` on Antigravity/Gemini, `QWEN.md` on Qwen); falls back to `$CLAUDE_PROJECT_DIR`/`$GEMINI_PROJECT_DIR`/process CWD if hook stdin omits `cwd` (never scanning Antigravity's plugin dir); skips `resume`/`fork` across both `source` and `trigger` fields to preserve prompt caches; `source: "compact"` / `PostCompact` / `--post-compact` expands the tracked-first dirty Artifact Trail (`<=12` files) with a 1-level tree; optional `--export-env` injects zero-token shell env hygiene (`PATH` + `.venv/bin`, `VIRTUAL_ENV`, isolated-`$HOME` Cargo/Rustup fallbacks, `GIT_PAGER=cat`, `PAGER=cat`, `NO_COLOR=1`) idempotently via `$CLAUDE_ENV_FILE`, Cursor `sessionStart` `"env"`, or OpenCode `ctx.shell.hook("create.before")` / `"shell.env"`; optional Claude `CwdChanged` (`--cwd-changed`) stays silent (`{}`) on intra-repo `cd` and emits a compact `<= 500 B` delta only on repo/worktree switches; `--compact` (`<= 500 B`, 1-level tree, plus optional `--skip-agent-types`) targets `SubagentStart` on Claude Code and Qwen Code (intentionally omitted on Codex CLI to preserve ~40K sibling prefix cache and on Cursor where `subagentStart` is a permission gate).
2. **Minimal 2-tool Stdio MCP server for Antigravity (`agent-fast mcp`)** — exposes only **`batch_search`** (up to 20 concurrent `text`/`regex`/`glob`/read-only `git` queries — including `rev-list`, `grep`, and `branch --list`, file-path target handling, and **stat-first `git diff`/`show` compaction** so large diffs always keep a per-file `(+A/-D)` index under the `≤ 8.8 KB` inline cap) and **`apply_edits`** (atomic or `bestEffort` multi-file/multi-hunk edits with adaptive closest-line hints + inline `verify` running with an **enriched user `PATH`**, `6.5 KB` default verify cap, and `Setpgid` process-group timeout cleanup). Antigravity's `mcp_config.json` launches `agent-fast mcp --schema-compat minimal`, keeping both pruned eager schemas `< 1,600 B` combined (each well under `1,280 B`, `eager: true`), amortizing Antigravity's per-call serial checks while leaving single commands to `rtk` and structural queries to `codegraph`.

### What stays native (by design)

| Capability | Handled by | Why |
| :--- | :--- | :--- |
| Compressing shell / build / test logs | [`rtk`](https://github.com/rtk-ai/rtk) | Transparent across single commands and all agents; no MCP schema overhead |
| Symbol / call-graph / AST navigation | [`codegraph`](https://github.com/colbymchenry/codegraph), `ast-grep`, LSP (`gopls`, Claude Code LSP) | Real AST/LSP semantics instead of regex outlines |
| Fast ranged file reads | Native `read_file` / `Read` | Already O(1) parallel / locally allowlisted |
| Multi-file edits in Claude Code / Codex | Native `Edit` / `apply_patch` | Preserves native diffs, staleness checks, and model post-training |

---

## Quick Start

### 1. Version-pinned installer (recommended — macOS & Linux, `arm64`/`amd64`)

Downloads the prebuilt static binary for your platform, verifies its **SHA-256** digest against `SHA256SUMS` (fails closed on mismatch), and atomically installs to `~/.local/bin/agent-fast` without `sudo`:

```bash
curl -fsSL https://raw.githubusercontent.com/Dankosik/agent-fast/v0.6.0/install.sh | AGENT_FAST_VERSION=v0.6.0 bash
```

Optional overrides: `AGENT_FAST_BIN_DIR=/custom/bin` (or `--bin-dir`), `--dry-run`, and `GITHUB_TOKEN` (sent strictly to `api.github.com` when resolving latest).

### 2. Go install (requires Go >= 1.24, zero external modules)

```bash
go install github.com/Dankosik/agent-fast/cmd/agent-fast@v0.6.0
```

### 3. Manual GitHub Releases download

Download `agent-fast-v0.6.0-<os>-<arch>.tar.gz` and `SHA256SUMS` from the [`v0.6.0` release](https://github.com/Dankosik/agent-fast/releases/tag/v0.6.0):

```bash
TAG=v0.6.0
OS=darwin   # or linux
ARCH=arm64  # or amd64
ARCHIVE="agent-fast-${TAG}-${OS}-${ARCH}.tar.gz"

curl -fsSLO "https://github.com/Dankosik/agent-fast/releases/download/${TAG}/${ARCHIVE}"
curl -fsSLO "https://github.com/Dankosik/agent-fast/releases/download/${TAG}/SHA256SUMS"
grep " ${ARCHIVE}\$" SHA256SUMS | shasum -a 256 -c -   # use sha256sum -c - on Linux
tar -xzf "${ARCHIVE}"
install -m 755 "agent-fast-${TAG}-${OS}-${ARCH}/agent-fast" "$HOME/.local/bin/agent-fast"
```

### 4. Build from source

```bash
git clone https://github.com/Dankosik/agent-fast.git
cd agent-fast
make check     # go vet + go test -race
make install   # installs ~/.local/bin/agent-fast
```

---

## What Gets Injected

Running `agent-fast snapshot --agent plain --cwd .` on this repository emits a deterministic, cache-friendly snapshot (`≤ 1.5 KB` full, `≤ 500 B` with `--compact`):

```text
[Workspace Snapshot (at session start)] agent-fast
git: main @310927a (clean)
commits:
  310927a Fix isolated-$HOME tool discovery & Rustup fallback, release v0.2.1
  cc6b8a4 Add SHA-256 verified installer, CHANGELOG, and v0.2.0 release polish
codegraph: none
go: github.com/Dankosik/agent-fast (go 1.24)
tools: Makefile (build, test, vet, check, install, install-plugin, clean), ci (2 workflows)
docs: README.md
tree:
  cmd/ [agent-fast/]
  internal/ [budget/, edit/, mcp/, search/, snapshot/]
  install.sh
```

On feature branches and linked worktrees, `git:` automatically adds `wt:` and `vs <base>: +A/-B commits, K files (+X/-Y)` in parallel; multi-root workspaces append compact `also:` lines; `--compact` trims to a 1-level tree inside `≤ 500 B`.

---

## Setup per Agent

| Agent | Integration | Target Config | Subagent Mode | Setup Command |
| :--- | :--- | :--- | :--- | :--- |
| **Claude Code** | `SessionStart` + `SubagentStart` (delta mode) | `~/.claude/settings.json` | `--compact` (`≤ 500 B`) | `agent-fast hook-config --agent claude` |
| **Codex CLI** | `SessionStart` only (+ Trust Gate) | `~/.codex/hooks.json` | Omitted (preserves ~40K sibling cache) | `agent-fast hook-config --agent codex` |
| **Google Antigravity** | `SessionStart` + 2 eager MCP tools | `~/.gemini/config/plugins/agent-fast` | — | `agent-fast install-plugin` |
| **Cursor** | `sessionStart` only | `~/.cursor/hooks.json` | Omitted (`subagentStart` is a permission gate) | `agent-fast hook-config --agent cursor` |
| **Gemini CLI** | `SessionStart` (`startup\|clear`, ms timeout) | `~/.gemini/settings.json` | — | `agent-fast hook-config --agent gemini` |
| **OpenCode** | Zero-dep dual v1/v2 ESM plugin (`.js`) | `~/.config/opencode/plugins/agent-fast-snapshot.js` | LRU cached per session (compaction-aware + context push) | `agent-fast hook-config --agent opencode` |
| **Qwen Code** | `SessionStart` (`startup\|clear\|compact`) + `SubagentStart` (ms timeout) | `~/.qwen/settings.json` | `--compact` (`≤ 500 B`) | `agent-fast hook-config --agent qwen` |

### Claude Code, Codex CLI, Cursor, Gemini CLI, and Qwen Code (snapshot hooks — no MCP needed)

Generate ready-to-merge hook JSON for your agent:

```bash
agent-fast hook-config --agent claude   # SessionStart (startup|clear|compact) + compact SubagentStart (add --export-env / --cwd-changed optionally) → merge into ~/.claude/settings.json
agent-fast hook-config --agent codex    # SessionStart only (preserves ~40K sibling subagent prefix cache) → merge into ~/.codex/hooks.json
agent-fast hook-config --agent cursor   # sessionStart only (add --export-env optionally; subagentStart is a permission gate) → merge into ~/.cursor/hooks.json
agent-fast hook-config --agent gemini   # SessionStart (startup|clear, ms timeout) → merge into ~/.gemini/settings.json
agent-fast hook-config --agent qwen     # SessionStart (startup|clear|compact) + compact SubagentStart (ms timeouts) → merge into ~/.qwen/settings.json
```

Pass `--subagent` (with `claude` or `qwen`) if you only need the compact `SubagentStart` snippet, `--export-env` (with `claude`, `cursor`, or `opencode`) for zero-token shell env hygiene, or `--cwd-changed` (with `claude`) for cross-repo/worktree directory switches.

> **Codex CLI Trust Gate:** Codex gates new `~/.codex/hooks.json` entries via `[hooks.state]` in `~/.codex/config.toml`. After adding or editing the `agent-fast` hook entry, start one interactive `codex` TUI session and approve the hook so it also executes in headless `codex exec` runs.

`snapshot` always fails open (`{}` with exit code `0`, or empty stdout for `opencode`/`plain`) on timeouts, `resume`/`fork` events, unreadable directories, `$HOME` / `/`, or malformed stdin — and returns immediately on complete JSON stdin even if a host keeps stdin open without EOF.

### OpenCode (zero-dependency `.js` ESM plugin)

Generate a ready-to-drop dual v1/v2 ESM plugin (`setup(ctx)` for OpenCode v2.2.7+ and `server(input)` for OpenCode v1) that runs `agent-fast snapshot --agent opencode` asynchronously once per session (512-entry LRU cache keyed strictly by `sessionID`, invalidated on `compaction`, failing open on errors or timeout). **Must use the `.js` extension** because OpenCode v2.2.7+ directory discovery scans `.ts` and `.js` only (ignoring `.mjs`):

```bash
mkdir -p ~/.config/opencode/plugins
agent-fast hook-config --agent opencode --bin ~/.local/bin/agent-fast \
  > ~/.config/opencode/plugins/agent-fast-snapshot.js
```

### Google Antigravity (`SessionStart` snapshot + 2 eager MCP tools)

Install the lightweight Antigravity plugin (`plugin.json`, `mcp_config.json` with `--schema-compat minimal` and `< 1,600 B` combined eager schema, `hooks.json` with `"enabled": true`, and empirical routing triggers in `rules/AGENTS.md` tailored for `agent-ready`):

```bash
agent-fast install-plugin --bin ~/.local/bin/agent-fast
agy plugin validate --strict ~/.gemini/config/plugins/agent-fast
```

Start a new Antigravity session to activate the hook and eager MCP tools.

---

## CLI Usage

```bash
# Check installed version
agent-fast version

# Inspect the full workspace snapshot for the current repository
agent-fast snapshot --agent plain --cwd .

# Inspect the post-compaction refresh or tree-free ultra-minimal snapshot
agent-fast snapshot --agent plain --cwd . --post-compact
agent-fast snapshot --agent plain --cwd . --no-tree

# Inspect the compact (<=500 B, 1-level tree) subagent snapshot
agent-fast snapshot --agent plain --cwd . --compact

# Audit snapshot latency, determinism, and installed agent hooks (read-only)
agent-fast doctor --cwd .

# Run concurrent searches from the CLI (useful for scripts & subagents)
agent-fast search --cwd . --text "SessionStart" --glob "**/*.go" --git "status --short"

# Apply atomic multi-file JSON edits from stdin with inline verification
agent-fast edit --cwd . --dry-run --verify "go test ./..." < edits.json

# Start the Stdio MCP server (supports NDJSON & Content-Length framing)
agent-fast mcp --tools batch_search,apply_edits --schema-compat minimal
```

---

## Benchmarks

Measured with `hyperfine --warmup 3` on Apple Silicon (`darwin/arm64`) for live `SessionStart` hook invocations (`v0.2.0`):

| Implementation / Scenario | Mean ± σ | Min … Max |
| :--- | ---: | ---: |
| **`agent-fast snapshot` (clean repo)** | **13.2 ms ± 3.2 ms** | 9.9 ms … 28.2 ms |
| **`agent-fast snapshot` (linked feature worktree + diffstat)** | **18.2 ms ± 5.2 ms** | 12.6 ms … 72.9 ms |
| Node.js `session-start.mjs` baseline | 117.7 ms ± 29.1 ms | 77.9 ms … 180.3 ms |

---

## Safety & Reliability

- **Fail-closed release verification**: `install.sh` verifies archive integrity via `SHA256SUMS` (`sha256sum` on Linux, `shasum -a 256` on macOS), installs atomically without `sudo`, cleans temporary directories on exit, and sends optional `GITHUB_TOKEN` exclusively to `api.github.com`.
- **Strict read-only `git` in `batch_search`**: runs `git` directly (never `sh -c`) with an explicit allowlist of read-only subcommands (`status`, `diff`, `log`, `show`, `branch` including `--list`/`-l`, `rev-parse`, `rev-list`, `grep`, `ls-files`, `ls-tree`, `merge-base`, `worktree list`, `stash list`/`show`, `blame`, `shortlog`, `describe`, `tag`, `remote`), injects `--no-ext-diff` / `--no-textconv` and `-c grep.fallbackToNoIndex=false` as appropriate, handles file paths in `path` via `filepath.Dir`, and blocks mutating, outside-repo, or config-injection flags (`-c`, `--no-index`, `-f`/`--file`, `-O`/`--open-files-in-pager`, `--filter=...sparse:path=`, `worktree add/remove/prune`, `stash push/pop/drop`, `branch -D`, `tag <name>`, etc.).
- **Stat-first diff compaction & enriched `PATH`**: `batch_search` preserves a per-file `(+A/-D)` diff index before truncating over-budget `git diff`/`show` output inside `≤ 8.8 KB`; `batch_search` and `apply_edits.verify` probe `$CARGO_HOME/bin`, `$GOPATH/bin`, and standard user/system bin dirs (`.local/bin`, `.cargo/bin`, `.local/share/mise/shims`, `go/bin` under both `$HOME` and the OS account home, plus `/opt/homebrew/bin`, `/usr/local/bin`) once via `sync.Once` without overriding existing `PATH` precedence, and backfill fallback `CARGO_HOME`/`RUSTUP_HOME` under isolated-`$HOME` profiles when unset.
- **Safe `apply_edits`**: rejects binary, UTF-16, and invalid UTF-8 files; preserves UTF-8 BOM, CRLF/LF line endings, file permissions, and symlinks; writes atomically via same-directory temp file + rename with full rollback on failure (or per-file commits under `bestEffort: true`, nudging `bestEffort` on `≥ 3`-file atomic failures); returns adaptive closest-line hints on drifted targets; and runs inline `verify` in its own process group (`Setpgid` + `WaitDelay=2s`) with a `6.5 KB` default output cap so timed-out child trees terminate cleanly without leaking background processes.
- **Prompt-injection sanitization of untrusted repo metadata**: strips Unicode Tags (`U+E0000–U+E007F`), bidi overrides/isolates, zero-width/variation selectors, C0/C1 control characters, ANSI CSI/OSC sequences, embedded line breaks, and XML delimiter brackets (`<`/`>`) from all repo-derived strings (commit subjects, branch names, file/dir paths, worktree names, package/target/script names), strictly allowlists version specs (`requires-python`, Go/Rust versions), and never reads `.env*` secrets or executes repository scripts during `SessionStart`.
- **No silent `$HOME`/`/` scans**: refuses to scan broad system/home directories (including both `$HOME` and the real OS account home) unless explicitly requested.

---

## Update & Uninstall

### Update

Re-run the pinned installer for the new release tag (or `go install github.com/Dankosik/agent-fast/cmd/agent-fast@vX.Y.Z`):

```bash
curl -fsSL https://raw.githubusercontent.com/Dankosik/agent-fast/v0.6.0/install.sh | AGENT_FAST_VERSION=v0.6.0 bash
```

If you use Google Antigravity, re-run `agent-fast install-plugin --bin ~/.local/bin/agent-fast` to refresh `plugin.json`, `mcp_config.json`, `hooks.json`, and `rules/AGENTS.md`.

### Uninstall

```bash
rm -f ~/.local/bin/agent-fast
rm -rf ~/.gemini/config/plugins/agent-fast                   # Google Antigravity plugin
rm -f ~/.config/opencode/plugins/agent-fast-snapshot.js      # OpenCode plugin
```

Then remove the `agent-fast snapshot` hook entries from any configured `~/.claude/settings.json`, `~/.codex/hooks.json`, `~/.cursor/hooks.json`, or `~/.qwen/settings.json`.

---

## Changelog & Security

- See [CHANGELOG.md](CHANGELOG.md) for release notes.
- See [SECURITY.md](SECURITY.md) for vulnerability reporting.

## Acknowledgements

Inspired by the empirical Antigravity latency analysis and batching concepts explored in [`INK-Q/agy-fast`](https://github.com/INK-Q/agy-fast) (MIT), re-architected from scratch in pure Go as a minimal cross-agent binary designed to pair with [`Dankosik/agent-ready`](https://github.com/Dankosik/agent-ready).

## License

[MIT](LICENSE)
