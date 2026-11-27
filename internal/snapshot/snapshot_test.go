package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildWorkspaceSnapshot(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "cmd", "app", "main.go"), "package main\n")
	writeTestFile(t, filepath.Join(dir, "node_modules", "ignored", "x.js"), "")
	writeTestFile(t, filepath.Join(dir, ".codegraph", "codegraph.db"), "sqlite-non-empty")
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(dir, "Cargo.toml"), "[workspace]\nmembers = [\n  \"crates/api\",\n  \"crates/auth\",\n]\n")
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"demo","scripts":{"test":"vitest","build":"tsc"}}`)
	writeTestFile(t, filepath.Join(dir, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
	writeTestFile(t, filepath.Join(dir, "pnpm-workspace.yaml"), "packages:\n  - web\n")
	writeTestFile(t, filepath.Join(dir, "mise.toml"), "[tools]\ngo = '1.24'\n")
	writeTestFile(t, filepath.Join(dir, "justfile"), "default:\n\techo hi\n")
	writeTestFile(t, filepath.Join(dir, "Makefile"), ".PHONY: build test\nbuild:\n\tgo build\ntest:\n\tgo test\n")
	writeTestFile(t, filepath.Join(dir, ".github", "workflows", "ci.yml"), "name: ci\n")
	writeTestFile(t, filepath.Join(dir, ".github", "workflows", "release.yaml"), "name: rel\n")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Demo\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), "# Agents\n")
	writeTestFile(t, filepath.Join(dir, "docs", "arch.md"), "# Arch\n")
	writeTestFile(t, filepath.Join(dir, "plans", "v2.md"), "# Plan\n")
	writeTestFile(t, filepath.Join(dir, ".agents", "skills", "demo", "SKILL.md"), "# Skill\n")

	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "go.mod", "README.md")
	runGitTest(t, dir, "commit", "-m", "initial commit")

	// Ensure DB mtime >= HEAD commit time (handles second-granularity filesystems).
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(dir, ".codegraph", "codegraph.db"), future, future); err != nil {
		t.Fatal(err)
	}

	out := Build(context.Background(), dir, DefaultOptions())
	if out == "" {
		t.Fatal("expected non-empty snapshot")
	}
	if len(out) > 1500 {
		t.Fatalf("snapshot exceeded 1500 bytes: %d\n%s", len(out), out)
	}
	for _, want := range []string{
		"git: main @",
		"initial commit",
		"codegraph: ready (use codegraph_explore or 'codegraph explore')",
		"go: example.com/demo (go 1.24)",
		"rust: cargo workspace [crates/api, crates/auth]",
		"node: pnpm (workspace) | scripts: build, test",
		"tools: mise.toml, justfile, Makefile (build, test), ci (2 workflows)",
		"docs: README.md, AGENTS.md, docs/ (1), plans/ (1), .agents/skills/ (1)",
		"cmd/ [app/]",
		"AGENTS.md, Cargo.toml, Makefile, README.md",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("snapshot missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "node_modules") {
		t.Errorf("snapshot should ignore node_modules:\n%s", out)
	}
	if strings.Contains(out, "vs main:") || strings.Contains(out, "vs origin/main:") {
		t.Errorf("default branch should not emit base diffstat:\n%s", out)
	}
}

func TestSnapshotDeterminism(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/det\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(dir, ".codegraph", "codegraph.db"), "db-bytes")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Det\n")

	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "go.mod")
	runGitTest(t, dir, "commit", "-m", "init")

	out1 := Build(context.Background(), dir, DefaultOptions())
	time.Sleep(15 * time.Millisecond)
	out2 := Build(context.Background(), dir, DefaultOptions())

	if out1 != out2 {
		t.Fatalf("snapshot is not byte-for-byte deterministic:\n--- 1 ---\n%s\n--- 2 ---\n%s", out1, out2)
	}
	for _, forbidden := range []string{"ago", "fetch_age"} {
		if strings.Contains(out1, forbidden) {
			t.Errorf("snapshot must not contain volatile time string %q:\n%s", forbidden, out1)
		}
	}
}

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

	info := probeTree(context.Background(), dir, AgentCodex, false)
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

func TestSectionBudgetGuarantees(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module github.com/acme/very-long-monorepo-service-name\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(dir, "Cargo.toml"), "[workspace]\nmembers = [\"crates/alpha\", \"crates/bravo\", \"crates/charlie\", \"crates/delta\", \"crates/echo\", \"crates/foxtrot\", \"crates/golf\"]\n")
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"scripts":{"build":"a","check":"b","dev":"c","e2e":"d","fmt":"e","lint":"f","preview":"g","test":"h","typecheck":"i","watch":"j"}}`)
	writeTestFile(t, filepath.Join(dir, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
	writeTestFile(t, filepath.Join(dir, "pnpm-workspace.yaml"), "packages:\n  - web\n")
	writeTestFile(t, filepath.Join(dir, "pyproject.toml"), "[project]\nname = 'x'\n")
	writeTestFile(t, filepath.Join(dir, "go.work"), "go 1.24\n")
	writeTestFile(t, filepath.Join(dir, "mise.toml"), "")
	writeTestFile(t, filepath.Join(dir, "justfile"), "")
	writeTestFile(t, filepath.Join(dir, "Taskfile.yml"), "")
	writeTestFile(t, filepath.Join(dir, "Makefile"), "build:\ntest:\nlint:\nfmt:\ncheck:\nclean:\ndev:\ndeploy:\n")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Huge\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), "# Agents\n")
	writeTestFile(t, filepath.Join(dir, "docs", "one.md"), "1")
	writeTestFile(t, filepath.Join(dir, "plans", "one.md"), "1")
	writeTestFile(t, filepath.Join(dir, "specs", "one.md"), "1")
	writeTestFile(t, filepath.Join(dir, ".agents", "skills", "s1", "SKILL.md"), "1")

	for i := 1; i <= 20; i++ {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("pkg-%02d", i), "mod.go"), "package p\n")
	}

	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "go.mod")
	runGitTest(t, dir, "commit", "-m", "feat(core): a very descriptive initial commit message that exercises line width capping cleanly")

	// Create 30 untracked dirty files so dirty list would blow linear truncation.
	for i := 1; i <= 30; i++ {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("dirty-file-%02d-long-name.txt", i)), "x")
	}

	out := Build(context.Background(), dir, DefaultOptions())
	if len(out) > 1500 {
		t.Fatalf("exceeded 1500 B: %d\n%s", len(out), out)
	}
	if !strings.Contains(out, "\ntree:\n") {
		t.Fatalf("tree section must survive under heavy git+meta pressure:\n%s", out)
	}
	if !strings.Contains(out, "codegraph: none") {
		t.Fatalf("expected explicit codegraph: none:\n%s", out)
	}
	if !strings.Contains(out, "docs:") {
		t.Fatalf("expected docs: line to survive meta cap:\n%s", out)
	}

	// Verify exact section byte caps.
	cgIdx := strings.Index(out, "\ncodegraph:")
	treeIdx := strings.Index(out, "\ntree:\n")
	if cgIdx < 0 || treeIdx < 0 || treeIdx <= cgIdx {
		t.Fatalf("unexpected section layout:\n%s", out)
	}
	headerGitBytes := cgIdx
	metaDocsBytes := treeIdx - (cgIdx + 1)
	if headerGitBytes > 520 {
		t.Errorf("header+git exceeded 520 B: %d\n%s", headerGitBytes, out[:cgIdx])
	}
	if metaDocsBytes > 380 {
		t.Errorf("meta+docs exceeded 380 B: %d\n%s", metaDocsBytes, out[cgIdx+1:treeIdx])
	}

	// Verify Claude cap is <= 320 B for header+git.
	claudeOpts := DefaultOptions()
	claudeOpts.Agent = AgentClaude
	claudeOut := Build(context.Background(), dir, claudeOpts)
	if len(claudeOut) > 1500 {
		t.Fatalf("claude output exceeded 1500 B: %d", len(claudeOut))
	}
	cIdx := strings.Index(claudeOut, "\ncodegraph:")
	if cIdx < 0 || cIdx > 320 {
		t.Errorf("claude header+git exceeded 320 B: %d\n%s", cIdx, claudeOut)
	}
}

func TestCompactMode(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "cmd", "app", "main.go"), "package main\n")
	writeTestFile(t, filepath.Join(dir, "internal", "core", "core.go"), "package core\n")
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/compact\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Compact\n")

	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "go.mod")
	runGitTest(t, dir, "commit", "-m", "initial commit that should not be printed in compact mode")
	writeTestFile(t, filepath.Join(dir, "dirty.txt"), "untracked")

	for _, opts := range []Options{
		{Compact: true},
		func() Options { o := DefaultOptions(); o.Compact = true; return o }(),
	} {
		out := Build(context.Background(), dir, opts)
		if out == "" {
			t.Fatal("expected non-empty compact snapshot")
		}
		if len(out) > DefaultCompactMaxBytes {
			t.Fatalf("compact snapshot exceeded %d B: %d\n%s", DefaultCompactMaxBytes, len(out), out)
		}
		if strings.Contains(out, "commits:") {
			t.Errorf("compact snapshot must omit commits:\n%s", out)
		}
		if strings.Contains(out, "  dirty:") {
			t.Errorf("compact snapshot must omit dirty file list:\n%s", out)
		}
		if !strings.Contains(out, "dirty)") {
			t.Errorf("compact snapshot should still show dirty count in git header:\n%s", out)
		}
		if strings.Contains(out, "[app/]") || strings.Contains(out, "[core/]") {
			t.Errorf("compact snapshot must use 1-level tree without child brackets:\n%s", out)
		}
		if !strings.Contains(out, "cmd/") || !strings.Contains(out, "internal/") {
			t.Errorf("compact snapshot missing top-level dirs:\n%s", out)
		}
	}
}

func TestFeatureBranchBaseDiffstatAndPackedRefs(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "a.txt"), "line1\nline2\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "a.txt")
	runGitTest(t, dir, "commit", "-m", "base commit")

	// Create a feature branch with 2 commits ahead and 1 behind main.
	runGitTest(t, dir, "checkout", "-b", "feat/oauth-pkce")
	writeTestFile(t, filepath.Join(dir, "a.txt"), "line1\nchanged\nadded\n")
	runGitTest(t, dir, "add", "a.txt")
	runGitTest(t, dir, "commit", "-m", "feat: update a")
	writeTestFile(t, filepath.Join(dir, "b.txt"), "new1\nnew2\n")
	runGitTest(t, dir, "add", "b.txt")
	runGitTest(t, dir, "commit", "-m", "feat: add b")

	// Advance main by 1 commit so feat/oauth-pkce is +2/-1 vs main.
	runGitTest(t, dir, "checkout", "main")
	writeTestFile(t, filepath.Join(dir, "c.txt"), "main-only\n")
	runGitTest(t, dir, "add", "c.txt")
	runGitTest(t, dir, "commit", "-m", "main commit")

	// Pack refs to verify packed-refs resolution works in pure Go!
	runGitTest(t, dir, "pack-refs", "--all")

	opts := DefaultOptions()
	opts.GitTimeout = 2 * time.Second

	// On default branch: NO "vs main:" line.
	mainOut := Build(context.Background(), dir, opts)
	if strings.Contains(mainOut, "vs main:") {
		t.Errorf("default branch should not emit vs base line:\n%s", mainOut)
	}

	// Switch back to feature branch: expect +2/-1 commits and diffstat for 2 files (+4/-1).
	runGitTest(t, dir, "checkout", "feat/oauth-pkce")
	featOut := Build(context.Background(), dir, opts)
	if !strings.Contains(featOut, "  vs main: +2/-1 commits, 2 files (+4/-1)") {
		t.Fatalf("expected exact feature branch vs main diffstat, got:\n%s", featOut)
	}

	// Simulate refs/remotes/origin/HEAD -> refs/remotes/origin/main.
	mainSHA := runGitTest(t, dir, "rev-parse", "main")
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "remotes", "origin", "main"), mainSHA+"\n")
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "remotes", "origin", "HEAD"), "ref: refs/remotes/origin/main\n")

	featOriginOut := Build(context.Background(), dir, opts)
	if !strings.Contains(featOriginOut, "  vs origin/main: +2/-1 commits, 2 files (+4/-1)") {
		t.Fatalf("expected origin/main base ref via origin/HEAD, got:\n%s", featOriginOut)
	}
}

func TestLinkedWorktreesAndCodeGraphTriState(t *testing.T) {
	parent := t.TempDir()
	mainDir := filepath.Join(parent, "acme")
	wtFeatDir := filepath.Join(parent, "acme-feat-auth")
	wtFixDir := filepath.Join(parent, "acme-fix-db")

	writeTestFile(t, filepath.Join(mainDir, "README.md"), "# Acme\n")
	runGitTest(t, mainDir, "init", "-b", "main")
	runGitTest(t, mainDir, "add", "README.md")
	runGitTest(t, mainDir, "commit", "-m", "init")

	runGitTest(t, mainDir, "worktree", "add", "-b", "feat/oauth-pkce", wtFeatDir)
	runGitTest(t, mainDir, "worktree", "add", "-b", "fix/pool", wtFixDir)

	// 1. No .codegraph anywhere -> codegraph: none. Also verify linked-worktree .git file never leaks into tree:.
	writeTestFile(t, filepath.Join(wtFeatDir, "submod", ".git"), "gitdir: ../.git/modules/submod\n")
	writeTestFile(t, filepath.Join(wtFeatDir, "submod", "lib.go"), "package submod\n")
	outNone := Build(context.Background(), wtFeatDir, DefaultOptions())
	if !strings.Contains(outNone, "codegraph: none\n") {
		t.Fatalf("expected 'codegraph: none', got:\n%s", outNone)
	}
	if treeIdx := strings.Index(outNone, "tree:\n"); treeIdx >= 0 {
		if strings.Contains(outNone[treeIdx:], ".git") {
			t.Fatalf("linked-worktree or submodule .git file leaked into tree:\n%s", outNone)
		}
	}
	// Worktree list should mark current with '*' first, then main, then alphabetical.
	wantWT := "  wt: acme-feat-auth* [feat/oauth-pkce], acme [main], acme-fix-db [fix/pool]"
	if !strings.Contains(outNone, wantWT) {
		t.Fatalf("expected worktree line %q, got:\n%s", wantWT, outNone)
	}

	// 2. Empty .codegraph/ (0-byte db & daemon.log only) -> still codegraph: none!
	writeTestFile(t, filepath.Join(mainDir, ".codegraph", "daemon.log"), "started\n")
	writeTestFile(t, filepath.Join(mainDir, ".codegraph", "codegraph.db"), "")
	outEmpty := Build(context.Background(), mainDir, DefaultOptions())
	if !strings.Contains(outEmpty, "codegraph: none\n") {
		t.Fatalf("expected empty .codegraph/ to report 'codegraph: none', got:\n%s", outEmpty)
	}

	// 3. Non-empty DB in main repo with mtime >= HEAD commit time -> main=ready, linked worktree=none in worktree!
	mainDB := filepath.Join(mainDir, ".codegraph", "codegraph.db")
	writeTestFile(t, mainDB, "real-sqlite-data")
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(mainDB, future, future); err != nil {
		t.Fatal(err)
	}

	outMainReady := Build(context.Background(), mainDir, DefaultOptions())
	if !strings.Contains(outMainReady, "codegraph: ready (use codegraph_explore or 'codegraph explore')") {
		t.Fatalf("expected ready in main repo, got:\n%s", outMainReady)
	}

	outWTFallback := Build(context.Background(), wtFeatDir, DefaultOptions())
	if !strings.Contains(outWTFallback, "codegraph: none in worktree (main repo indexed)") {
		t.Fatalf("expected worktree fallback message, got:\n%s", outWTFallback)
	}

	// 4. Stale DB: mtime strictly older than HEAD commit timestamp -> stale!
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(mainDB, past, past); err != nil {
		t.Fatal(err)
	}
	outStale := Build(context.Background(), mainDir, DefaultOptions())
	if !strings.Contains(outStale, "codegraph: stale (run 'codegraph sync' or use rg)") {
		t.Fatalf("expected stale message, got:\n%s", outStale)
	}

	// 5. .codegraph-wsl with sqlite3 file works too.
	wslDB := filepath.Join(wtFixDir, ".codegraph-wsl", "index.sqlite3")
	writeTestFile(t, wslDB, "wsl-sqlite")
	if err := os.Chtimes(wslDB, future, future); err != nil {
		t.Fatal(err)
	}
	outWSL := Build(context.Background(), wtFixDir, DefaultOptions())
	if !strings.Contains(outWSL, "codegraph: ready (use codegraph_explore or 'codegraph explore')") {
		t.Fatalf("expected ready for .codegraph-wsl, got:\n%s", outWSL)
	}
}

func TestClaudeDeltaOmissions(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Repo\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), "# Agents\n")
	writeTestFile(t, filepath.Join(dir, "CLAUDE.md"), "# Claude\n")
	writeTestFile(t, filepath.Join(dir, "Makefile"), "test:\n\tgo test\n")
	writeTestFile(t, filepath.Join(dir, "docs", "guide.md"), "# Guide\n")

	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "README.md", "AGENTS.md", "CLAUDE.md", "Makefile", "docs/guide.md")
	runGitTest(t, dir, "commit", "-m", "initial commit")
	runGitTest(t, dir, "checkout", "-b", "feat/delta")
	writeTestFile(t, filepath.Join(dir, "extra.go"), "package main\n")
	runGitTest(t, dir, "add", "extra.go")
	runGitTest(t, dir, "commit", "-m", "feat: delta work")
	writeTestFile(t, filepath.Join(dir, "wip.txt"), "dirty\n")

	codexOpts := DefaultOptions()
	codexOpts.Agent = AgentCodex
	codexOpts.GitTimeout = 2 * time.Second
	codexOut := Build(context.Background(), dir, codexOpts)

	claudeOpts := DefaultOptions()
	claudeOpts.Agent = AgentClaude
	claudeOpts.GitTimeout = 2 * time.Second
	claudeOut := Build(context.Background(), dir, claudeOpts)

	// Codex gets full dirty list, commits, AGENTS.md, CLAUDE.md.
	for _, want := range []string{"  dirty: ?? wip.txt", "commits:", "feat: delta work", "AGENTS.md", "CLAUDE.md"} {
		if !strings.Contains(codexOut, want) {
			t.Errorf("codex snapshot missing %q:\n%s", want, codexOut)
		}
	}

	// Claude omits dirty list, commits, AGENTS.md, CLAUDE.md, and prints see gitStatus + delta facts!
	for _, want := range []string{
		"1 dirty; see gitStatus)",
		"  vs main: +1/-0 commits, 1 file (+1/-0)",
		"docs: README.md, docs/ (1)",
	} {
		if !strings.Contains(claudeOut, want) {
			t.Errorf("claude snapshot missing %q:\n%s", want, claudeOut)
		}
	}
	for _, forbid := range []string{"  dirty:", "commits:", "AGENTS.md", "CLAUDE.md"} {
		if strings.Contains(claudeOut, forbid) {
			t.Errorf("claude snapshot should omit %q:\n%s", forbid, claudeOut)
		}
	}
}

func TestSubpathAndGitRootFallback(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "packages", "web")
	writeTestFile(t, filepath.Join(root, "Cargo.toml"), "[workspace]\nmembers = [\"crates/core\"]\n")
	writeTestFile(t, filepath.Join(root, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
	writeTestFile(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages:\n  - packages/*\n")
	writeTestFile(t, filepath.Join(root, "mise.toml"), "")
	writeTestFile(t, filepath.Join(root, "README.md"), "# Root\n")
	writeTestFile(t, filepath.Join(root, "docs", "design.md"), "# Design\n")
	writeTestFile(t, filepath.Join(root, ".codegraph", "codegraph.db"), "indexed")
	writeTestFile(t, filepath.Join(sub, "package.json"), `{"name":"web","scripts":{"dev":"vite","build":"vite build"}}`)
	writeTestFile(t, filepath.Join(sub, "src", "index.ts"), "export {}\n")

	runGitTest(t, root, "init", "-b", "main")
	runGitTest(t, root, "add", "README.md")
	runGitTest(t, root, "commit", "-m", "root init")

	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(root, ".codegraph", "codegraph.db"), future, future); err != nil {
		t.Fatal(err)
	}

	out := Build(context.Background(), sub, DefaultOptions())
	for _, want := range []string{
		"[Workspace Snapshot] web",
		"subpath: packages/web",
		"codegraph: ready (use codegraph_explore or 'codegraph explore')",
		"rust: cargo workspace [crates/core]",
		"node: pnpm (workspace) | scripts: build, dev",
		"tools: mise.toml",
		"docs: README.md, docs/ (1)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("subpath snapshot missing %q:\n%s", want, out)
		}
	}
}

func TestMultiRootBuildAndWorkspaceDirs(t *testing.T) {
	// 1. Unit test HookPayload.WorkspaceDirs deduplication and priority.
	p := &HookPayload{
		Cwd:                 "/tmp/a",
		WorkspacePaths:      []string{"/tmp/a/", "/tmp/b", "  "},
		WorkspacePathsSnake: []string{"/tmp/b", "/tmp/c"},
		WorkspaceRoots:      []string{"/tmp/d"},
		WorkspaceRootsSnake: []string{"/tmp/c", "/tmp/e"},
	}
	got := p.WorkspaceDirs()
	want := []string{"/tmp/a", "/tmp/b", "/tmp/c", "/tmp/d", "/tmp/e"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("WorkspaceDirs() = %v, want %v", got, want)
	}

	// 2. Antigravity subagent with empty workspacePaths and valid cwd still succeeds.
	parent := t.TempDir()
	repoA := filepath.Join(parent, "repo-a")
	repoB := filepath.Join(parent, "repo-b")
	repoC := filepath.Join(parent, "repo-c")
	repoD := filepath.Join(parent, "repo-d")
	repoE := filepath.Join(parent, "repo-e")

	for _, r := range []string{repoA, repoB, repoC, repoD, repoE} {
		writeTestFile(t, filepath.Join(r, "README.md"), "# "+filepath.Base(r)+"\n")
		runGitTest(t, r, "init", "-b", "main")
		runGitTest(t, r, "add", "README.md")
		runGitTest(t, r, "commit", "-m", "init")
	}
	runGitTest(t, repoC, "checkout", "-b", "feat/x")
	writeTestFile(t, filepath.Join(repoC, "dirty.txt"), "x")

	subPayload := fmt.Sprintf(`{"cwd":%q,"workspacePaths":[],"conversationId":"sub-1"}`, repoA)
	subRaw := RunHook(context.Background(), strings.NewReader(subPayload), AgentAuto, "", DefaultOptions())
	if !strings.Contains(subRaw, "[Workspace Snapshot] repo-a") {
		t.Fatalf("expected Antigravity subagent with empty workspacePaths to use cwd, got: %s", subRaw)
	}

	// 3. Multi-root RunHook emits compact "also:" for up to 3 secondary safe roots (+1 more for 4th).
	multiPayload := fmt.Sprintf(
		`{"cwd":%q,"workspacePaths":[%q,%q,%q,%q,%q,"/"],"conversationId":"multi-1"}`,
		repoA, repoA, repoB, repoC, repoD, repoE,
	)
	multiRaw := RunHook(context.Background(), strings.NewReader(multiPayload), AgentAgy, "", DefaultOptions())
	var agy struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(multiRaw), &agy); err != nil {
		t.Fatalf("failed to parse agy json: %v\n%s", err, multiRaw)
	}
	if len(agy.InjectSteps) != 1 {
		t.Fatalf("expected 1 injectStep, got: %s", multiRaw)
	}
	text := agy.InjectSteps[0].SystemMessage.SystemMessage
	if len(text) > 1500 {
		t.Fatalf("multi-root snapshot exceeded 1500 B: %d\n%s", len(text), text)
	}
	for _, wantSub := range []string{
		"[Workspace Snapshot] repo-a",
		"also:",
		"repo-b (main, clean)",
		"repo-c (feat/x, 1 dirty)",
		"repo-d (main, clean)",
		"+1 more",
	} {
		if !strings.Contains(text, wantSub) {
			t.Errorf("multi-root snapshot missing %q:\n%s", wantSub, text)
		}
	}
	if strings.Contains(text, "repo-e") {
		t.Errorf("multi-root snapshot should cap secondary roots at 3:\n%s", text)
	}

	// 4. Empty payload & empty fallback -> fail-open "{}".
	emptyOut := RunHook(context.Background(), strings.NewReader(`{"workspacePaths":[]}`), AgentAgy, "", DefaultOptions())
	if emptyOut != "{}\n" {
		t.Fatalf("expected fail-open '{}\\n', got %q", emptyOut)
	}
}

func TestIsUnsafeWorkspaceDir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err == nil && !IsUnsafeWorkspaceDir(home) {
		t.Fatalf("expected $HOME (%s) to be unsafe", home)
	}
	if !IsUnsafeWorkspaceDir("/") {
		t.Fatal("expected / to be unsafe")
	}
	if IsUnsafeWorkspaceDir(t.TempDir()) {
		t.Fatal("expected temp project dir to be safe")
	}
}

func TestReadPayloadNonBlockingNoEOF(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	go func() {
		_, _ = pw.Write([]byte(`{"cwd":"/tmp/demo","conversationId":"abc"}`))
		// Deliberately keep pipe open without EOF!
	}()

	start := time.Now()
	p, ok := ReadPayloadNonBlocking(pr, 2*time.Second)
	elapsed := time.Since(start)
	if !ok || p == nil || p.Cwd != "/tmp/demo" {
		t.Fatalf("expected decoded payload, got ok=%v payload=%+v", ok, p)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("ReadPayloadNonBlocking stalled waiting for EOF: %v", elapsed)
	}
	if got := p.DetectAgent(); got != AgentAgy {
		t.Fatalf("expected AgentAgy, got %q", got)
	}
}

func TestParseAgentFormatAndHookOutputContracts(t *testing.T) {
	parseCases := []struct {
		in   string
		want AgentFormat
		ok   bool
	}{
		{"", AgentAuto, true},
		{"auto", AgentAuto, true},
		{"agy", AgentAgy, true},
		{"antigravity", AgentAgy, true},
		{"claude", AgentClaude, true},
		{"claude-code", AgentClaude, true},
		{"codex", AgentCodex, true},
		{"cursor", AgentCursor, true},
		{"opencode", AgentOpenCode, true},
		{"open-code", AgentOpenCode, true},
		{"qwen", AgentQwen, true},
		{"qwen-code", AgentQwen, true},
		{"plain", AgentPlain, true},
		{"text", AgentPlain, true},
		{"unknown", "", false},
	}
	for _, tc := range parseCases {
		got, ok := ParseAgentFormat(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseAgentFormat(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	cases := []struct {
		agent AgentFormat
		check func(t *testing.T, raw string)
	}{
		{
			agent: AgentAgy,
			check: func(t *testing.T, raw string) {
				var m struct {
					InjectSteps []struct {
						SystemMessage struct {
							SystemMessage string `json:"systemMessage"`
						} `json:"systemMessage"`
					} `json:"injectSteps"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if len(m.InjectSteps) != 1 || m.InjectSteps[0].SystemMessage.SystemMessage != "hello" {
					t.Fatalf("unexpected agy payload: %s", raw)
				}
			},
		},
		{
			agent: AgentClaude,
			check: func(t *testing.T, raw string) {
				var m struct {
					HookSpecificOutput struct {
						HookEventName     string `json:"hookEventName"`
						AdditionalContext string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.HookSpecificOutput.HookEventName != "SessionStart" || m.HookSpecificOutput.AdditionalContext != "hello" {
					t.Fatalf("unexpected claude payload: %s", raw)
				}
			},
		},
		{
			agent: AgentCodex,
			check: func(t *testing.T, raw string) {
				var m struct {
					HookSpecificOutput struct {
						HookEventName     string `json:"hookEventName"`
						AdditionalContext string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.HookSpecificOutput.HookEventName != "SessionStart" || m.HookSpecificOutput.AdditionalContext != "hello" {
					t.Fatalf("unexpected codex payload: %s", raw)
				}
			},
		},
		{
			agent: AgentQwen,
			check: func(t *testing.T, raw string) {
				var m struct {
					HookSpecificOutput struct {
						HookEventName     string `json:"hookEventName"`
						AdditionalContext string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.HookSpecificOutput.HookEventName != "SessionStart" || m.HookSpecificOutput.AdditionalContext != "hello" {
					t.Fatalf("unexpected qwen payload: %s", raw)
				}
			},
		},
		{
			agent: AgentCursor,
			check: func(t *testing.T, raw string) {
				var m struct {
					AdditionalContext string `json:"additional_context"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.AdditionalContext != "hello" {
					t.Fatalf("unexpected cursor payload: %s", raw)
				}
			},
		},
		{
			agent: AgentOpenCode,
			check: func(t *testing.T, raw string) {
				if raw != "hello\n" {
					t.Fatalf("expected plain text for opencode, got %q", raw)
				}
			},
		},
		{
			agent: AgentPlain,
			check: func(t *testing.T, raw string) {
				if raw != "hello\n" {
					t.Fatalf("expected plain text, got %q", raw)
				}
			},
		},
	}

	for _, tc := range cases {
		raw := FormatHookOutput(tc.agent, "hello")
		tc.check(t, raw)
	}

	// Empty output contracts.
	if got := FormatHookOutput(AgentOpenCode, ""); got != "" {
		t.Fatalf("expected empty string for opencode empty output, got %q", got)
	}
	if got := FormatHookOutput(AgentQwen, ""); got != "{}\n" {
		t.Fatalf("expected '{}\\n' for qwen empty output, got %q", got)
	}

	// SubagentStart event name propagation via RunHook.
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Sub\n")
	payload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SubagentStart"}`, dir)
	opts := DefaultOptions()
	opts.Compact = true
	raw := RunHook(context.Background(), strings.NewReader(payload), AgentClaude, "", opts)
	var subResp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(raw), &subResp); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, raw)
	}
	if subResp.HookSpecificOutput.HookEventName != "SubagentStart" {
		t.Fatalf("expected hookEventName=SubagentStart, got %q", subResp.HookSpecificOutput.HookEventName)
	}
	if len(subResp.HookSpecificOutput.AdditionalContext) == 0 || len(subResp.HookSpecificOutput.AdditionalContext) > DefaultCompactMaxBytes {
		t.Fatalf("unexpected compact additionalContext length: %d", len(subResp.HookSpecificOutput.AdditionalContext))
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
			want: "node: bun (workspace) | scripts: test",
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

func TestEdgeCasesUnbornDetachedNonGitAndWorktreeCap(t *testing.T) {
	// 1. Non-git directory.
	nonGit := t.TempDir()
	writeTestFile(t, filepath.Join(nonGit, "README.md"), "# Plain\n")
	writeTestFile(t, filepath.Join(nonGit, "src", "app.py"), "print(1)\n")
	outNonGit := Build(context.Background(), nonGit, DefaultOptions())
	if strings.Contains(outNonGit, "git:") {
		t.Errorf("non-git dir should omit git section:\n%s", outNonGit)
	}
	if !strings.Contains(outNonGit, "codegraph: none") || !strings.Contains(outNonGit, "src/ [app.py]") {
		t.Errorf("non-git snapshot missing expected sections:\n%s", outNonGit)
	}

	// 2. Unborn git repository (0 commits).
	unborn := t.TempDir()
	runGitTest(t, unborn, "init", "-b", "main")
	writeTestFile(t, filepath.Join(unborn, "hello.txt"), "hi\n")
	outUnborn := Build(context.Background(), unborn, DefaultOptions())
	if !strings.Contains(outUnborn, "git: main (unborn) (1 dirty)") {
		t.Errorf("unexpected unborn git line:\n%s", outUnborn)
	}
	if strings.Contains(outUnborn, "vs main:") || strings.Contains(outUnborn, "commits:") {
		t.Errorf("unborn repo should omit vs/commits:\n%s", outUnborn)
	}

	// 3. Detached HEAD + >4 worktrees cap (+N) + WAL codegraph freshness.
	parent := t.TempDir()
	mainDir := filepath.Join(parent, "repo")
	writeTestFile(t, filepath.Join(mainDir, "a.txt"), "1\n")
	runGitTest(t, mainDir, "init", "-b", "main")
	runGitTest(t, mainDir, "add", "a.txt")
	runGitTest(t, mainDir, "commit", "-m", "first")
	sha := runGitTest(t, mainDir, "rev-parse", "HEAD")

	// Create 5 linked worktrees (total 6 -> should show 4 + ", +2").
	var wtDirs []string
	for i := 1; i <= 5; i++ {
		wt := filepath.Join(parent, fmt.Sprintf("wt-%d", i))
		runGitTest(t, mainDir, "worktree", "add", "-b", fmt.Sprintf("b-%d", i), wt)
		wtDirs = append(wtDirs, wt)
	}
	runGitTest(t, wtDirs[4], "checkout", "--detach", sha)

	// Old codegraph.db + fresh non-empty codegraph.db-wal -> ready!
	dbPath := filepath.Join(wtDirs[4], ".codegraph", "codegraph.db")
	walPath := dbPath + "-wal"
	writeTestFile(t, dbPath, "sqlite-header")
	writeTestFile(t, walPath, "wal-frames")
	past := time.Now().Add(-2 * time.Hour)
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(dbPath, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(walPath, future, future); err != nil {
		t.Fatal(err)
	}

	outDetached := Build(context.Background(), wtDirs[4], DefaultOptions())
	if !strings.Contains(outDetached, "git: HEAD (detached) @") {
		t.Errorf("expected detached HEAD line:\n%s", outDetached)
	}
	if !strings.Contains(outDetached, "  wt: wt-5* [@") || !strings.Contains(outDetached, ", +2") {
		t.Errorf("expected 4 worktrees with current first and '+2' overflow:\n%s", outDetached)
	}
	if !strings.Contains(outDetached, "codegraph: ready") {
		t.Errorf("expected fresh WAL to make codegraph ready:\n%s", outDetached)
	}
}

func TestGitDiffExternalConfigHardening(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "main.go")
	runGitTest(t, dir, "commit", "-m", "init")

	runGitTest(t, dir, "checkout", "-b", "feat/ext-diff")
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n// changed\n")
	runGitTest(t, dir, "add", "main.go")
	runGitTest(t, dir, "commit", "-m", "feat: change main.go")

	// Configure a failing external diff driver via both repo config and env.
	runGitTest(t, dir, "config", "diff.external", "/bin/false")
	t.Setenv("GIT_EXTERNAL_DIFF", "/bin/false")

	// Direct runGit diff with --no-ext-diff must succeed (no "-c diff.external=" failure and no /bin/false execution).
	if out, err := runGit(context.Background(), dir, "diff", "--no-ext-diff", "main...HEAD"); err != nil || !strings.Contains(out, "+// changed") {
		t.Fatalf("runGit diff --no-ext-diff failed: err=%v out=%q", err, out)
	}

	opts := DefaultOptions()
	opts.GitTimeout = 2 * time.Second
	snap := Build(context.Background(), dir, opts)
	if !strings.Contains(snap, "  vs main: +1/-0 commits, 1 file (+1/-0)") {
		t.Fatalf("expected base diffstat despite diff.external=/bin/false, got:\n%s", snap)
	}
}

func TestTrimListLineClosesDelimiters(t *testing.T) {
	cases := []struct {
		line     string
		maxBytes int
		want     string
	}{
		{
			line:     "rust: cargo workspace [crates/api, crates/auth, crates/core]",
			maxBytes: 42,
			want:     "rust: cargo workspace [crates/api...]",
		},
		{
			line:     "tools: Makefile (build, test, lint, fmt)",
			maxBytes: 32,
			want:     "tools: Makefile (build...)",
		},
		{
			line:     "rust: cargo workspace [crates/alpha-very-long]",
			maxBytes: 34,
			want:     "rust: cargo workspace [crates/...]",
		},
		{
			line:     "node: pnpm (workspace) | scripts: build, test, lint",
			maxBytes: 40,
			want:     "node: pnpm (workspace)...",
		},
		{
			line:     "tools: Makefile (build)",
			maxBytes: 21,
			want:     "tools: Makefile...",
		},
	}
	for _, tc := range cases {
		got := trimListLine(tc.line, tc.maxBytes)
		if len(got) > tc.maxBytes {
			t.Errorf("trimListLine(%q, %d) exceeded maxBytes (%d): %q", tc.line, tc.maxBytes, len(got), got)
		}
		if got != tc.want {
			t.Errorf("trimListLine(%q, %d) = %q, want %q", tc.line, tc.maxBytes, got, tc.want)
		}
	}
}
