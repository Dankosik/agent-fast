package snapshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeTreeFilterBeforeSlice(t *testing.T) {
	dir := t.TempDir()
	// Create 26 real directories + 5 ignored directories + .DS_Store.
	for i := 1; i <= 26; i++ {
		if err := os.MkdirAll(filepath.Join(dir, fmt.Sprintf("dir-%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, ign := range []string{"node_modules", "dist", "target", ".cache", ".git"} {
		if err := os.MkdirAll(filepath.Join(dir, ign), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(dir, ".DS_Store"), "junk")

	info := probeTree(context.Background(), dir, false)
	if len(info.dirs) != 24 {
		t.Fatalf("expected 24 probed dirs, got %d", len(info.dirs))
	}
	if info.omittedDirs != 2 {
		t.Fatalf("expected exact omittedDirs=2 (excluding ignored dirs), got %d", info.omittedDirs)
	}
	if len(info.files) != 0 {
		t.Fatalf("expected .DS_Store to be filtered out, got files=%v", info.files)
	}

	rendered := formatTree(info, 2000, false)
	if !strings.Contains(rendered, "+2 more dirs") {
		t.Fatalf("expected exact '+2 more dirs' in rendered tree, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "node_modules") || strings.Contains(rendered, ".DS_Store") {
		t.Fatalf("ignored entries leaked into tree:\n%s", rendered)
	}
}

func TestCargoWorkspaceMembersParser(t *testing.T) {
	isWS, members := parseCargoWorkspaceMembers(`
[workspace]
resolver = "2"
# members = ["commented-out"]
members = [
    "crates/api",
    'crates/auth', # inline comment
    "crates/core",
]

[workspace.dependencies]
serde = "1.0"
`)
	if !isWS {
		t.Fatal("expected isWorkspace=true")
	}
	want := "crates/api,crates/auth,crates/core"
	if strings.Join(members, ",") != want {
		t.Fatalf("members = %v, want %s", members, want)
	}

	isWS2, members2 := parseCargoWorkspaceMembers("[package]\nname = \"solo\"\n")
	if isWS2 || len(members2) != 0 {
		t.Fatalf("expected non-workspace crate, got isWS=%v members=%v", isWS2, members2)
	}
}

func TestNodePackageManagerDetection(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name: "bun lock with workspaces",
			files: map[string]string{
				"package.json": `{"workspaces":["packages/*"],"scripts":{"test":"bun test"}}`,
				"bun.lock":     "",
			},
			want: "node: bun (workspace: packages/*) | scripts: test",
		},
		{
			name: "yarn lock",
			files: map[string]string{
				"package.json": `{"scripts":{"build":"tsc"}}`,
				"yarn.lock":    "",
			},
			want: "node: yarn | scripts: build",
		},
		{
			name: "packageManager fallback",
			files: map[string]string{
				"package.json": `{"packageManager":"pnpm@9.1.0","scripts":{"lint":"eslint"}}`,
			},
			want: "node: pnpm | scripts: lint",
		},
		{
			name: "npm default",
			files: map[string]string{
				"package.json":      `{"scripts":{"dev":"next dev"}}`,
				"package-lock.json": "{}",
			},
			want: "node: npm | scripts: dev",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			for name, body := range tc.files {
				writeTestFile(t, filepath.Join(d, name), body)
			}
			got := probeNodeMeta([]string{d})
			if got != tc.want {
				t.Fatalf("probeNodeMeta() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTreeNonDotFirstDotdirCollapseIgnoreAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	// 5 dotdirs + 3 real code dirs + ignored noise dirs + noisy root files + symlinked dir.
	for _, rel := range []string{
		".agents/skills/s1/SKILL.md",
		".claude/settings.json",
		".codex/config.toml",
		".cursor/agents/a.md",
		".github/workflows/ci.yml",
		".artifacts/report.md",
		".sqlx/query-abc.json",
		".tmp/scratch.txt",
		".mise/locks/x",
		"crates/api/lib.rs",
		"internal/core/core.go",
		"src/main.ts",
		"Cargo.toml",
		"Cargo.lock",
		"Makefile",
		"LICENSE",
		"CHANGELOG.md",
		"SECURITY.md",
		".gitignore",
		".env",
		".env.local",
		".env.example",
		"tsconfig.tsbuildinfo",
		"..repo-backup.bundle",
		"..wip.patch",
		".eslintcache",
		"README.md",
		"AGENTS.md",
	} {
		writeTestFile(t, filepath.Join(dir, rel), "x\n")
	}
	// Symlink to a directory inside .cursor (e.g. rules -> real-rules).
	realRules := filepath.Join(dir, "real-rules")
	writeTestFile(t, filepath.Join(realRules, "r1.md"), "rule\n")
	if err := os.Symlink(realRules, filepath.Join(dir, "linked-rules")); err != nil {
		t.Fatal(err)
	}

	info := probeTree(context.Background(), dir, false)
	rendered := formatTree(info, 1200, false)

	// Code dirs (and symlinked dir) must appear, never crowded out by dotdirs,
	// and no trailing dotdirs: summary line should be emitted.
	for _, want := range []string{
		"  crates/ [api/]",
		"  internal/ [core/]",
		"  linked-rules/ [r1.md]",
		"  src/ [main.ts]",
		"Cargo.toml, Makefile, .env.example",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("tree missing %q:\n%s", want, rendered)
		}
	}
	for _, forbid := range []string{
		"dotdirs:", ".claude/", ".codex/", ".cursor/",
		".artifacts", ".sqlx", ".tmp", ".mise", ".env,", ".env.local",
		".tsbuildinfo", "..repo-backup", "..wip.patch", ".eslintcache",
		"README.md", "AGENTS.md", "Cargo.lock", "LICENSE", "CHANGELOG.md", "SECURITY.md", ".gitignore",
	} {
		if strings.Contains(rendered, forbid) {
			t.Errorf("tree should filter %q:\n%s", forbid, rendered)
		}
	}

	// Regular code dirs receive the reclaimed tree budget (no dotReserve subtracted).
	tightCap := len(rendered)
	tightRendered := formatTree(info, tightCap, false)
	if strings.Contains(tightRendered, "dotdirs:") || strings.Contains(tightRendered, "more dirs") {
		t.Fatalf("tight tree (cap=%d B) must keep all regular dirs without dotdirs:/overflow:\n%s", tightCap, tightRendered)
	}
	for _, wantDir := range []string{"  crates/", "  internal/", "  linked-rules/", "  real-rules/", "  src/"} {
		if !strings.Contains(tightRendered, wantDir) {
			t.Errorf("tight tree (cap=%d B) should keep all regular code dirs with reclaimed budget, missing %q:\n%s", tightCap, wantDir, tightRendered)
		}
	}

	// Compact mode must also order regular dirs ahead of dotdirs.
	compactInfo := probeTree(context.Background(), dir, true)
	compactRendered := formatTree(compactInfo, 220, true)
	cratesIdx := strings.Index(compactRendered, "crates/")
	githubIdx := strings.Index(compactRendered, ".github/")
	if cratesIdx < 0 || (githubIdx >= 0 && cratesIdx > githubIdx) {
		t.Fatalf("compact tree should order code dirs before dotdirs:\n%s", compactRendered)
	}
}

func TestMakefileIncludeJustfileMiseScriptsPriorityAndDocs(t *testing.T) {
	dir := t.TempDir()
	// 1. Makefile with 1-level include + multi-target rules + define block + traversal guard.
	writeTestFile(t, filepath.Join(dir, "Makefile"), "include make/common.mk\n-include make/extra.mk\ninclude ../escape.mk\n")
	writeTestFile(t, filepath.Join(dir, "make", "common.mk"), `
IMAGE ?= ghcr.io/acme/svc:1.0.0
define my_macro
fake_target:
	echo hi
endef
.PHONY: help build test lint
help:
	@echo help
alpha-task:
	@echo a
beta-task:
	@echo b
gamma-task:
	@echo g
delta-task:
	@echo d
build:
	go build ./...
test test-package:
	go test ./...
lint lint-package:
	go vet ./...
`)
	writeTestFile(t, filepath.Join(dir, "make", "extra.mk"), "check:\n\t@echo check\nfmt:\n\tgofmt -w .\n")

	// 2. justfile with variables, private recipes, default, and parameterized recipes.
	writeTestFile(t, filepath.Join(dir, "justfile"), `
set shell := ["bash", "-euo", "pipefail", "-c"]
base_ref := env("BASE_REF", "origin/main")
default:
    @just --list
[private]
secret-helper:
    echo nope
_internal:
    echo nope
alpha:
    echo a
beta:
    echo b
gamma:
    echo g
delta:
    echo d
build:
    cargo build
run:
    cargo run
[positional-arguments]
test *args:
    cargo nextest run
lint-changed base=base_ref:
    echo lint
lint:
    cargo clippy
fmt:
    cargo fmt
`)

	// 3. mise.toml with [tools] including github:/cargo: prefixes and platforms subtable.
	writeTestFile(t, filepath.Join(dir, "mise.toml"), `
[tools]
go = "1.24"
just = "1.59.0"
cargo-nextest = "0.9.148"
cargo-deny = "0.20.2"
"github:Boshen/cargo-shear" = "1.14.0"
"cargo:sqlx-cli" = { version = "0.9.0" }
"npm:@redocly/cli" = "2.53.3"

[tools."github:oasdiff/oasdiff"]
version = "1.32.1"

[tools."github:oasdiff/oasdiff".platforms]
macos-arm64 = { asset_pattern = "oasdiff" }
`)

	// 4. package.json with many bench:* scripts that should NOT crowd out canonical scripts.
	writeTestFile(t, filepath.Join(dir, "package.json"), `{
  "scripts": {
    "bench:1": "x", "bench:2": "x", "bench:3": "x", "bench:4": "x",
    "bench:5": "x", "bench:6": "x", "bench:7": "x", "bench:8": "x",
    "bench:9": "x", "dev": "vite", "build": "tsc", "test": "vitest",
    "lint": "eslint", "typecheck": "tsc --noEmit"
  }
}`)
	writeTestFile(t, filepath.Join(dir, "bun.lock"), "")

	// 5. Large Cargo.toml (>10 KB) with [workspace] near the end.
	bigCargo := strings.Repeat("# padding comment line for large Cargo.toml testing\n", 220) +
		"\n[workspace]\nmembers = [\"crates/a\", \"crates/b\"]\n"
	writeTestFile(t, filepath.Join(dir, "Cargo.toml"), bigCargo)

	// 6. docs/ with adr/ & decisions/ + top-level decisions/ + AGENTS.md/CLAUDE.md.
	writeTestFile(t, filepath.Join(dir, "README.md"), "# R\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), "# A\n")
	writeTestFile(t, filepath.Join(dir, "CLAUDE.md"), "# C\n")
	writeTestFile(t, filepath.Join(dir, "docs", "adr", "001.md"), "# ADR\n")
	writeTestFile(t, filepath.Join(dir, "decisions", "D-1.md"), "# Dec\n")

	metaPlain := probeProjectMeta(dir, "", AgentPlain)
	joinedLangs := strings.Join(metaPlain.langLines, "\n")
	if !strings.Contains(joinedLangs, "rust: cargo workspace [crates/a, crates/b]") {
		t.Errorf("expected >10KB Cargo.toml workspace to parse, got:\n%s", joinedLangs)
	}
	if !strings.Contains(joinedLangs, "node: bun | scripts: dev, build, test, lint, typecheck, bench:1, bench:2, bench:3, +6") {
		t.Errorf("expected canonical scripts prioritized over bench:*, got:\n%s", joinedLangs)
	}
	for _, want := range []string{
		"mise.toml (cargo-nextest, cargo-deny, cargo-shear, sqlx-cli, +2)",
		"justfile (run, build, test, lint, fmt, alpha, +4)",
		"Makefile (build, test, check, lint, fmt, help, alpha-task, beta-task, +4)",
	} {
		if !strings.Contains(metaPlain.toolsLine, want) {
			t.Errorf("toolsLine missing %q:\n%s", want, metaPlain.toolsLine)
		}
	}
	for _, forbid := range []string{"secret-helper", "_internal", "fake_target", "IMAGE"} {
		if strings.Contains(metaPlain.toolsLine, forbid) {
			t.Errorf("toolsLine leaked %q:\n%s", forbid, metaPlain.toolsLine)
		}
	}
	if metaPlain.docsLine != "docs: README.md, AGENTS.md, CLAUDE.md, docs/ (1, adr/), decisions/ (1)" {
		t.Errorf("unexpected plain docsLine: %q", metaPlain.docsLine)
	}

	// OpenCode & Codex hide AGENTS.md (natively preloaded) while keeping CLAUDE.md.
	for _, ag := range []AgentFormat{AgentCodex, AgentOpenCode} {
		m := probeProjectMeta(dir, "", ag)
		if strings.Contains(m.docsLine, "AGENTS.md") || !strings.Contains(m.docsLine, "CLAUDE.md") {
			t.Errorf("%s docsLine should hide AGENTS.md and keep CLAUDE.md: %q", ag, m.docsLine)
		}
	}
}

func TestPolyglotSubdirFallbackAndNonGitWorkspaces(t *testing.T) {
	// 1. Polyglot monorepo without root manifests.
	mono := t.TempDir()
	writeTestFile(t, filepath.Join(mono, "api", "go.mod"), "module x/api\n")
	writeTestFile(t, filepath.Join(mono, "worker", "go.mod"), "module x/worker\n")
	writeTestFile(t, filepath.Join(mono, "ml", "pyproject.toml"), "[project]\n")
	writeTestFile(t, filepath.Join(mono, ".hidden", "Cargo.toml"), "[package]\n")
	m := probeProjectMeta(mono, "", AgentPlain)
	langs := strings.Join(m.langLines, "\n")
	if !strings.Contains(langs, "go: subdirs [api/, worker/]") || !strings.Contains(langs, "python: subdirs [ml/]") {
		t.Fatalf("expected polyglot subdir fallback, got:\n%s", langs)
	}
	if strings.Contains(langs, "rust:") {
		t.Fatalf("subdir fallback should ignore dotdirs:\n%s", langs)
	}

	// 2. Multi-repo meta-workspace (pure Go, 0 git spawns).
	ws := t.TempDir()
	writeTestFile(t, filepath.Join(ws, "svc-a", ".git", "HEAD"), "ref: refs/heads/main\n")
	writeTestFile(t, filepath.Join(ws, "svc-b", ".git", "HEAD"), "ref: refs/heads/feat/v2\n")
	writeTestFile(t, filepath.Join(ws, "wt-meta", "HEAD"), "ref: refs/heads/fix/bug\n")
	writeTestFile(t, filepath.Join(ws, "svc-a.fix-bug", ".git"), "gitdir: "+filepath.Join(ws, "wt-meta")+"\n")
	if err := os.MkdirAll(filepath.Join(ws, "shared-docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", "") // prove 0 subprocess spawns!
	wsOut := Build(context.Background(), ws, DefaultOptions())
	for _, want := range []string{
		"(multi-repo workspace: 2 repos, 1 worktree)",
		"svc-a [main]",
		"svc-b [feat/v2]",
		"svc-a.fix-bug [fix/bug]",
		"other dirs:",
		"shared-docs/",
	} {
		if !strings.Contains(wsOut, want) {
			t.Errorf("meta-workspace missing %q:\n%s", want, wsOut)
		}
	}
	if strings.Contains(wsOut, "codegraph:") {
		t.Errorf("meta-workspace should omit codegraph: none:\n%s", wsOut)
	}

	// 3. Large container (>50 dirs).
	big := t.TempDir()
	for i := 1; i <= 55; i++ {
		sub := filepath.Join(big, fmt.Sprintf("item-%02d", i))
		if i <= 30 {
			writeTestFile(t, filepath.Join(sub, ".git", "HEAD"), "ref: refs/heads/main\n")
		} else if i <= 40 {
			writeTestFile(t, filepath.Join(sub, ".git"), "gitdir: /nowhere\n")
		} else {
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	bigOut := Build(context.Background(), big, DefaultOptions())
	for _, want := range []string{
		"(container: 55 dirs)",
		"summary: 30 git repos, 10 worktrees, 15 other dirs",
		"repos: item-01, item-02",
	} {
		if !strings.Contains(bigOut, want) {
			t.Errorf("large container missing %q:\n%s", want, bigOut)
		}
	}
	if len(bigOut) > DefaultCompactMaxBytes {
		t.Errorf("large container output should stay super compact, got %d B:\n%s", len(bigOut), bigOut)
	}
}

func TestTreePerDirCapPreventsStarvation(t *testing.T) {
	dir := t.TempDir()
	// Verbose early directories with very long filenames (like ADRs and SQL migrations).
	for i := 1; i <= 10; i++ {
		writeTestFile(t, filepath.Join(dir, "decisions", fmt.Sprintf("ADR-%03d-long-architecture-decision-record-title-example.md", i)), "# ADR\n")
		writeTestFile(t, filepath.Join(dir, "migrations", fmt.Sprintf("202611280000%02d_create_very_long_table_name_for_audit.sql", i)), "SELECT 1;\n")
		writeTestFile(t, filepath.Join(dir, "plans", fmt.Sprintf("00%d-detailed-implementation-plan-document.md", i)), "# Plan\n")
		writeTestFile(t, filepath.Join(dir, "scripts", fmt.Sprintf("check-repository-guard-invariant-%02d.mjs", i)), "// js\n")
	}
	writeTestFile(t, filepath.Join(dir, "api", "openapi.yaml"), "openapi: 3.1.0\n")
	writeTestFile(t, filepath.Join(dir, "docs", "guide.md"), "# Guide\n")
	writeTestFile(t, filepath.Join(dir, "services", "gateway", "main.rs"), "fn main() {}\n")
	writeTestFile(t, filepath.Join(dir, "src", "app.tsx"), "export {}\n")
	writeTestFile(t, filepath.Join(dir, "tools", "gen.go"), "package main\n")

	info := probeTree(context.Background(), dir, false)
	rendered := formatTree(info, 620, false)
	if len(rendered) > 620 {
		t.Fatalf("tree exceeded 620 B cap: %d\n%s", len(rendered), rendered)
	}
	for _, want := range []string{"  api/", "  decisions/", "  migrations/", "  services/", "  src/", "  tools/"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("verbose early dirs starved %q:\n%s", want, rendered)
		}
	}
}

func TestMakefileJustfileMiseParserEdgeCases(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	writeTestFile(t, filepath.Join(outsideDir, "secret.mk"), "leaked-target:\n\techo nope\n")
	if err := os.MkdirAll(filepath.Join(dir, "make"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.mk"), filepath.Join(dir, "make", "escape.mk")); err != nil {
		t.Fatal(err)
	}

	// Makefile: ::= / :::= assignments, override define, double-colon rule, and symlink escape guard.
	writeTestFile(t, filepath.Join(dir, "Makefile"), `
include make/escape.mk
FOO ::= bar
BAR :::= baz
override define my_override
fake_inside_override:
	@echo no
endef
clean::
	rm -rf dist
build:
	go build ./...
`)
	makeTargets, _ := parseMakeTargetsWithIncludes(dir, mustReadFile(t, filepath.Join(dir, "Makefile")), 8)
	joinedMake := strings.Join(makeTargets, ",")
	if joinedMake != "clean,build" {
		t.Fatalf("parseMakeTargetsWithIncludes() = %q, want %q", joinedMake, "clean,build")
	}

	// justfile: [doc("...private...")] is public, [no-cd, private] is private, elsewhere: not dropped, triple-quoted strings ignored.
	justRaw := []byte(`
msg := """
fake_triple: not a recipe
"""
raw_msg := '''
fake_single: not a recipe
'''
cmd_out := ` + "```" + `
fake_tick: not a recipe
` + "```" + `
[doc("Run private integration suite")]
check:
    echo ok
[no-cd, private]
hidden-task:
    echo secret
elsewhere:
    echo ok
`)
	recipes, _ := parseJustfileRecipes(justRaw, 8)
	joinedJust := strings.Join(recipes, ",")
	if joinedJust != "check,elsewhere" {
		t.Fatalf("parseJustfileRecipes() = %q, want %q", joinedJust, "check,elsewhere")
	}

	// mise.toml: dotted task/tool keys and multiline strings containing [section]-like lines.
	miseTasksRaw := []byte(`
[tasks]
build.run = """
[tools]
fake_tool = "1.0"
"""
build.description = "Build project"
test.run = "cargo test"
`)
	kind, shown, extra := parseMiseToml(miseTasksRaw, false)
	if kind != "tasks" || strings.Join(shown, ",") != "build,test" || extra != 0 {
		t.Fatalf("parseMiseToml(tasks) = (%q, %v, %d), want (tasks, [build test], 0)", kind, shown, extra)
	}

	miseToolsRaw := []byte(`
[tools]
"cargo:sqlx-cli".version = "0.9.0"
"cargo:sqlx-cli".locked = true
ruff = "0.17.4"
`)
	kind2, shown2, extra2 := parseMiseToml(miseToolsRaw, false)
	if kind2 != "tools" || strings.Join(shown2, ",") != "sqlx-cli,ruff" || extra2 != 0 {
		t.Fatalf("parseMiseToml(tools) = (%q, %v, %d), want (tools, [sqlx-cli ruff], 0)", kind2, shown2, extra2)
	}
}

func TestNonGitWorkspaceManifestGuardSymlinkGitAndBracketTrim(t *testing.T) {
	// 1. Non-git dir with its own root go.mod + 2 nested git repos must stay in normal project mode.
	proj := t.TempDir()
	writeTestFile(t, filepath.Join(proj, "go.mod"), "module example.com/rootproj\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(proj, "vendor-a", ".git", "HEAD"), "ref: refs/heads/main\n")
	writeTestFile(t, filepath.Join(proj, "vendor-b", ".git", "HEAD"), "ref: refs/heads/main\n")
	projOut := Build(context.Background(), proj, DefaultOptions())
	if strings.Contains(projOut, "multi-repo workspace") {
		t.Fatalf("non-git project with root go.mod should not enter meta-workspace mode:\n%s", projOut)
	}
	if !strings.Contains(projOut, "go: example.com/rootproj (go 1.24)") {
		t.Fatalf("expected standard Go project snapshot, got:\n%s", projOut)
	}

	// 2. Meta-workspace with symlinked .git directory classifies child as repo, not worktree.
	ws := t.TempDir()
	realGitDir := filepath.Join(t.TempDir(), "real-git")
	writeTestFile(t, filepath.Join(realGitDir, "HEAD"), "ref: refs/heads/release\n")
	if err := os.MkdirAll(filepath.Join(ws, "repo-sym"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realGitDir, filepath.Join(ws, "repo-sym", ".git")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(ws, "repo-normal", ".git", "HEAD"), "ref: refs/heads/main\n")
	wsOut := Build(context.Background(), ws, DefaultOptions())
	if !strings.Contains(wsOut, "(multi-repo workspace: 2 repos)") || !strings.Contains(wsOut, "repo-sym [release]") {
		t.Fatalf("expected symlinked .git dir to classify as repo with branch, got:\n%s", wsOut)
	}

	// 3. formatWrappedSection closes open '[' bracket cleanly when truncating a single long item.
	lines := formatWrappedSection("worktrees:", "  ", []string{"very-long-worktree-name [feat/very-long-branch-name]"}, 96, 46)
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines from formatWrappedSection, got %v", lines)
	}
	if strings.Count(lines[1], "[") != strings.Count(lines[1], "]") {
		t.Fatalf("formatWrappedSection left unclosed bracket: %q", lines[1])
	}
}

func TestRustAndPythonMetadataEnrichment(t *testing.T) {
	// 1. Single-crate Cargo.toml with name, edition, rust-version, and multiline description trap.
	cargoSingle := `
[package]
name = "targetwarden"
version = "0.1.1"
edition = "2024"
rust-version = "1.85"
description = """
[workspace]
members = ["fake"]
"""
`
	if got := formatCargoMeta(parseCargoToml(cargoSingle)); got != "rust: targetwarden (edition 2024, rust 1.85)" {
		t.Fatalf("single crate formatCargoMeta() = %q", got)
	}

	// 2. Single-crate with inherited/inline-table edition must not leak TOML syntax.
	cargoInherited := `
[package]
name = 'solo_bin' # inline comment
edition.workspace = true
rust-version = { workspace = true }
`
	if got := formatCargoMeta(parseCargoToml(cargoInherited)); got != "rust: solo_bin" {
		t.Fatalf("inherited crate formatCargoMeta() = %q", got)
	}

	// 3. Workspace with [workspace.package] edition & rust-version.
	cargoWS := `
[workspace]
members = ["crates/api", "crates/core"]

[workspace.package]
edition = "2024"
rust-version = "1.86"
`
	if got := formatCargoMeta(parseCargoToml(cargoWS)); got != "rust: cargo workspace [crates/api, crates/core] (edition 2024, rust 1.86)" {
		t.Fatalf("workspace formatCargoMeta() = %q", got)
	}

	// 4. Minimal Cargo.toml falls back to "rust: cargo crate".
	if got := formatCargoMeta(parseCargoToml("[package]\nversion = \"0.1.0\"\n")); got != "rust: cargo crate" {
		t.Fatalf("minimal Cargo.toml formatCargoMeta() = %q", got)
	}

	// 5. Python pyproject.toml cases: uv lockfile, poetry fallback, hatch+uv priority, minimal fallback.
	pyCases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name: "uv lockfile with PEP 621",
			files: map[string]string{
				"pyproject.toml": "[project]\nname = \"evalkit\"\nrequires-python = \">=3.12\"\n",
				"uv.lock":        "version = 1\n",
			},
			want: "python: evalkit (uv, >=3.12)",
		},
		{
			name: "poetry legacy sections",
			files: map[string]string{
				"pyproject.toml": "[tool.poetry]\nname = \"billing-svc\"\n\n[tool.poetry.dependencies]\npython = \"^3.11\"\n",
				"poetry.lock":    "",
			},
			want: "python: billing-svc (poetry, ^3.11)",
		},
		{
			name: "uv section wins over earlier hatch build backend",
			files: map[string]string{
				"pyproject.toml": "[tool.hatch.build.targets.wheel]\npackages = [\"src/app\"]\n\n[project]\nname = \"app\"\nrequires-python = \">=3.13\"\n\n[tool.uv]\ndev-dependencies = []\n",
			},
			want: "python: app (uv, >=3.13)",
		},
		{
			name: "minimal pyproject fallback",
			files: map[string]string{
				"pyproject.toml": "[build-system]\nrequires = [\"setuptools\"]\n",
			},
			want: "python: pyproject.toml",
		},
	}
	for _, tc := range pyCases {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			for name, body := range tc.files {
				writeTestFile(t, filepath.Join(d, name), body)
			}
			if got := probePythonMeta([]string{d}); got != tc.want {
				t.Fatalf("probePythonMeta() = %q, want %q", got, tc.want)
			}
		})
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
