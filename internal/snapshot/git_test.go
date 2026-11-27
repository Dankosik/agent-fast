package snapshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
