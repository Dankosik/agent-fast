package snapshot

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	if !strings.Contains(outMainReady, "codegraph: ready\n") {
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
	if !strings.Contains(outWSL, "codegraph: ready\n") {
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
	wantHeader := fmt.Sprintf("[Workspace Snapshot (at session start)] %s (packages/web)", filepath.Base(root))
	for _, want := range []string{
		wantHeader,
		"codegraph: ready\n",
		"rust: cargo workspace [crates/core]",
		"node: pnpm (workspace: packages/*) | scripts: build, dev",
		"tools: mise.toml",
		"docs: README.md, docs/ (1)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("subpath snapshot missing %q:\n%s", want, out)
		}
	}

	// Dirty file at repo root MUST still be reported when cwd is a clean subdirectory.
	runGitTest(t, root, "add", ".")
	runGitTest(t, root, "commit", "-m", "commit all")
	writeTestFile(t, filepath.Join(root, "README.md"), "# Modified at root\n")
	outDirtyFromSub := Build(context.Background(), sub, DefaultOptions())
	if !strings.Contains(outDirtyFromSub, "(1 dirty)") || !strings.Contains(outDirtyFromSub, "M README.md") {
		t.Errorf("expected repo-wide dirty detection from clean subpath, got:\n%s", outDirtyFromSub)
	}
}

func TestEdgeCasesUnbornDetachedNonGitAndWorktreeCap(t *testing.T) {
	// 1. Non-git directory omits git: and codegraph: none.
	nonGit := t.TempDir()
	writeTestFile(t, filepath.Join(nonGit, "README.md"), "# Plain\n")
	writeTestFile(t, filepath.Join(nonGit, "src", "app.py"), "print(1)\n")
	outNonGit := Build(context.Background(), nonGit, DefaultOptions())
	if strings.Contains(outNonGit, "git:") {
		t.Errorf("non-git dir should omit git section:\n%s", outNonGit)
	}
	if strings.Contains(outNonGit, "codegraph:") {
		t.Errorf("non-git dir without .codegraph should omit codegraph line:\n%s", outNonGit)
	}
	if !strings.Contains(outNonGit, "src/ [app.py]") {
		t.Errorf("non-git snapshot missing expected tree:\n%s", outNonGit)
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
	if strings.Contains(outDetached, "  vs main:") {
		t.Errorf("detached HEAD should skip vs base diffstat:\n%s", outDetached)
	}
	if !strings.Contains(outDetached, "  wt: wt-5* [@") || !strings.Contains(outDetached, ", +2") {
		t.Errorf("expected 4 worktrees with current first and '+2' overflow:\n%s", outDetached)
	}
	if !strings.Contains(outDetached, "codegraph: ready") {
		t.Errorf("expected fresh WAL to make codegraph ready:\n%s", outDetached)
	}
}

func TestDirtyAggregationWorktreeFastPathAndDisambiguation(t *testing.T) {
	// 1. Dirty aggregation (>6 files) sorts buckets by count DESC, then alpha ASC.
	dirty := []string{
		"M internal/a.go",
		"M internal/b.go",
		"M internal/c.go",
		"?? .agents/x.md",
		"?? .agents/y.md",
		"?? .agents/z.md",
		"R old/foo.go -> cmd/bar.go",
		"M Makefile",
	}
	lines := formatDirtyLines(dirty, 140)
	if len(lines) != 1 {
		t.Fatalf("expected single aggregated dirty line, got %v", lines)
	}
	wantDirty := "  dirty: 8 files (.agents/ 3, internal/ 3, cmd/ 1, root 1)"
	if lines[0] != wantDirty {
		t.Fatalf("formatDirtyLines() = %q, want %q", lines[0], wantDirty)
	}

	// 2. Worktree prefix stripping and duplicate basename disambiguation.
	wts := []worktreeInfo{
		{name: "billing", path: "/repos/billing", branch: "main", isCurrent: true, isMain: true},
		{name: "billing", path: "/Users/me/.codex/worktrees/ab12/billing", branch: "codex/fix"},
		{name: "billing.feat-auth", path: "/repos/billing.feat-auth", branch: "feat/auth"},
	}
	gotWT := formatWorktreesLine(wts, 0, 130)
	if !strings.Contains(gotWT, "billing* [main]") || !strings.Contains(gotWT, "codex/billing [codex/fix]") || !strings.Contains(gotWT, "feat-auth [feat/auth]") {
		t.Fatalf("unexpected formatted worktrees line: %q", gotWT)
	}

	// 3. Worktree fast path (>16 linked worktrees) avoids scanning every worktree.
	parent := t.TempDir()
	mainDir := filepath.Join(parent, "bigrepo")
	writeTestFile(t, filepath.Join(mainDir, "a.txt"), "1\n")
	runGitTest(t, mainDir, "init", "-b", "main")
	runGitTest(t, mainDir, "add", "a.txt")
	runGitTest(t, mainDir, "commit", "-m", "init")

	// Create 18 fake metadata dirs in .git/worktrees/ to exercise >16 fast path without 18 git checkouts.
	for i := 1; i <= 18; i++ {
		if err := os.MkdirAll(filepath.Join(mainDir, ".git", "worktrees", fmt.Sprintf("wt-%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := inspectGitMeta(mainDir)
	gotList, overflow := listGitWorktrees(meta)
	if len(gotList) != 1 || overflow != 18 {
		t.Fatalf("expected fast-path [main*] + overflow=18, got len=%d overflow=%d", len(gotList), overflow)
	}
	fastLine := formatWorktreesLine(gotList, overflow, 130)
	if fastLine != "  wt: bigrepo* [main] (+18 linked)" {
		t.Fatalf("unexpected fast-path wt line: %q", fastLine)
	}
}

func TestCodeGraphUnknownStatusBranchSwitchAndClaudeZeroSpawns(t *testing.T) {
	// 1. Unknown status when headCommitTime == 0 on a committed git repo.
	metaCommitted := &gitMeta{headBranch: "main", headSHA: "abcdef1", headMtime: 1000}
	if got := formatCodeGraphStatus(metaCommitted, true, 2000, false, 0); got != "codegraph: present (status unknown)" {
		t.Fatalf("expected unknown status on headCommitTime=0, got %q", got)
	}

	// 2. Branch switch to an older commit (HEAD mtime > dbMtime > headCommitTime) must be stale.
	metaSwitched := &gitMeta{headBranch: "old-branch", headSHA: "1234567", headMtime: 5000}
	if got := formatCodeGraphStatus(metaSwitched, true, 4000, false, 3000); !strings.HasPrefix(got, "codegraph: stale") {
		t.Fatalf("expected stale after switching to older commit, got %q", got)
	}

	// 3. Pure-Go headSHA + Claude zero-spawn guarantee on default branch without .codegraph.
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/zerospawn\n\ngo 1.24\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "go.mod")
	runGitTest(t, dir, "commit", "-m", "init")
	runGitTest(t, dir, "pack-refs", "--all")
	wantShort := runGitTest(t, dir, "rev-parse", "--short=7", "HEAD")

	// Empty PATH proves Claude default-branch snapshot works with ZERO git subprocess spawns.
	t.Setenv("PATH", "")
	opts := DefaultOptions()
	opts.Agent = AgentClaude
	out := Build(context.Background(), dir, opts)
	if !strings.Contains(out, "git: main @"+wantShort) {
		t.Fatalf("expected pure-Go @%s with empty PATH on Claude, got:\n%s", wantShort, out)
	}

	// 4. Compact mode omits diff --shortstat file counts on feature branches.
	// Restore PATH via separate subtest? No, t.Setenv resets at end of test; create subtest or save PATH.
}

func TestCompactSkipsDiffShortstat(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "a.txt"), "line1\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "a.txt")
	runGitTest(t, dir, "commit", "-m", "base")
	runGitTest(t, dir, "checkout", "-b", "feat/compact-no-shortstat")
	writeTestFile(t, filepath.Join(dir, "a.txt"), "line1\nline2\n")
	runGitTest(t, dir, "add", "a.txt")
	runGitTest(t, dir, "commit", "-m", "change")

	opts := DefaultOptions()
	opts.Compact = true
	opts.GitTimeout = 2 * time.Second
	out := Build(context.Background(), dir, opts)
	if !strings.Contains(out, "  vs main: +1/-0 commits") {
		t.Fatalf("compact mode should still report commit counts vs base, got:\n%s", out)
	}
	if strings.Contains(out, "file (+") || strings.Contains(out, "files (+") {
		t.Fatalf("compact mode must skip diff --shortstat:\n%s", out)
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

func TestDirtyAggregationSingularAndWorktreeOtherLabel(t *testing.T) {
	// 1. Exactly 1 remaining directory bucket uses singular "+1 dir)", never "+1 dirs)".
	dirty6Dirs := []string{
		"M a/1.go", "M a/2.go",
		"M b/1.go", "M b/2.go",
		"M c/1.go",
		"M d/1.go",
		"M e/1.go",
		"M f/1.go",
	}
	got := formatDirtyAggregated(dirty6Dirs, 160)
	if !strings.HasSuffix(got, ", +1 dir)") {
		t.Fatalf("expected singular ', +1 dir)' suffix, got %q", got)
	}

	// 2. When the remaining bucket is root, uses "+1 more)" rather than "+1 dir)".
	dirtyWithRoot := []string{
		"M a/1.go", "M a/2.go",
		"M b/1.go", "M b/2.go",
		"M c/1.go", "M c/2.go",
		"M d/1.go", "M d/2.go",
		"M e/1.go", "M e/2.go",
		"M README.md",
	}
	gotRoot := formatDirtyAggregated(dirtyWithRoot, 160)
	if !strings.HasSuffix(gotRoot, ", +1 more)") {
		t.Fatalf("expected ', +1 more)' when remaining bucket is root, got %q", gotRoot)
	}

	// 3. Linked worktree >16 fast-path: if main is dropped due to tight cap, label says "(+N other)" not "(+N linked)".
	wts := []worktreeInfo{
		{name: "cd-checkout-sha", path: "/repos/rust/.claude/worktrees/cd-checkout-sha", branch: "claude/cd-checkout-sha", isCurrent: true, isMain: false},
		{name: "rust-service-template-rest", path: "/repos/rust", branch: "main", isCurrent: false, isMain: true},
	}
	wide := formatWorktreesLine(wts, 228, 130)
	if !strings.HasSuffix(wide, " (+228 linked)") {
		t.Fatalf("expected '(+228 linked)' when main is shown, got %q", wide)
	}
	tight := formatWorktreesLine(wts, 228, 66)
	if !strings.HasSuffix(tight, " (+229 other)") {
		t.Fatalf("expected '(+229 other)' when main is omitted, got %q", tight)
	}
}

func TestChainedSymrefToPackedRefAndSubsecondCodeGraph(t *testing.T) {
	// 1. Chained loose symref -> packed ref resolves headSHA in pure Go with 0 git spawns.
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/symref\n\ngo 1.24\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "go.mod")
	runGitTest(t, dir, "commit", "-m", "init")
	runGitTest(t, dir, "pack-refs", "--all")
	wantShort := runGitTest(t, dir, "rev-parse", "--short=7", "HEAD")

	// Point HEAD -> refs/heads/alias -> refs/heads/main (where refs/heads/main exists only in packed-refs).
	writeTestFile(t, filepath.Join(dir, ".git", "refs", "heads", "alias"), "ref: refs/heads/main\n")
	writeTestFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/alias\n")

	t.Setenv("PATH", "")
	meta := inspectGitMeta(dir)
	if meta == nil || meta.headSHA != wantShort {
		t.Fatalf("expected chained symref to packed-ref headSHA=%q, got meta=%+v", wantShort, meta)
	}

	// 2. Sub-second HEAD mtime newer than DB mtime within the SAME second marks codegraph stale.
	sec := int64(1_700_000_000)
	metaSameSec := &gitMeta{
		headBranch:    "old",
		headSHA:       "1234567",
		headMtime:     sec,
		headMtimeNano: sec*1e9 + 500_000_000,
	}
	got := formatCodeGraphStatusDetailed(metaSameSec, true, sec, sec*1e9+100_000_000, false, sec-60)
	if !strings.HasPrefix(got, "codegraph: stale") {
		t.Fatalf("expected same-second newer HEAD mtime to report stale, got %q", got)
	}
}

func TestCommitsSkipsBoilerplateMergeCommits(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "main.go")
	runGitTest(t, dir, "commit", "-m", "feat: initial implementation")

	// Branch off and add a real commit.
	runGitTest(t, dir, "checkout", "-b", "release/v0.1.1")
	writeTestFile(t, filepath.Join(dir, "fix.go"), "package main\n// fix\n")
	runGitTest(t, dir, "add", "fix.go")
	runGitTest(t, dir, "commit", "-m", "fix(ci): align directory accounting")

	// Advance main so merge creates a real 2-parent merge commit, simulating GitHub PR merge.
	runGitTest(t, dir, "checkout", "main")
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "main note\n")
	runGitTest(t, dir, "add", "notes.txt")
	runGitTest(t, dir, "commit", "-m", "docs: add release notes")
	runGitTest(t, dir, "merge", "--no-ff", "release/v0.1.1", "-m", "Merge pull request #3 from user/release/v0.1.1")

	mergeSHA := runGitTest(t, dir, "rev-parse", "--short=7", "HEAD")

	opts := DefaultOptions()
	opts.GitTimeout = 2 * time.Second
	out := Build(context.Background(), dir, opts)

	// Header must keep real HEAD SHA (the merge commit).
	if !strings.Contains(out, "git: main @"+mergeSHA) {
		t.Fatalf("expected header to report actual HEAD merge SHA @%s:\n%s", mergeSHA, out)
	}
	// commits: must skip the boilerplate PR merge subject and show the 2 real commits.
	if strings.Contains(out, "Merge pull request #3") {
		t.Errorf("commits: should skip boilerplate PR merge commit:\n%s", out)
	}
	for _, want := range []string{"fix(ci): align directory accounting", "docs: add release notes"} {
		if !strings.Contains(out, want) {
			t.Errorf("commits: missing substantive commit %q:\n%s", want, out)
		}
	}

	// Custom non-boilerplate 2-parent merge commit must be kept.
	runGitTest(t, dir, "checkout", "-b", "feat/custom-merge")
	writeTestFile(t, filepath.Join(dir, "schema.sql"), "CREATE TABLE t (id INT);\n")
	runGitTest(t, dir, "add", "schema.sql")
	runGitTest(t, dir, "commit", "-m", "feat: add schema")
	runGitTest(t, dir, "checkout", "main")
	runGitTest(t, dir, "merge", "--no-ff", "feat/custom-merge", "-m", "Merge schema migration v2 with backfill")

	outCustom := Build(context.Background(), dir, opts)
	if !strings.Contains(outCustom, "Merge schema migration v2 with backfill") {
		t.Errorf("commits: should retain custom non-boilerplate merge commit:\n%s", outCustom)
	}

	// 1-parent commit whose subject starts with "Merge branch 'x'" must NOT be skipped.
	writeTestFile(t, filepath.Join(dir, "single.txt"), "1\n")
	runGitTest(t, dir, "add", "single.txt")
	runGitTest(t, dir, "commit", "-m", "Merge branch 'squashed-fix' notes")
	outSingle := Build(context.Background(), dir, opts)
	if !strings.Contains(outSingle, "Merge branch 'squashed-fix' notes") {
		t.Errorf("commits: should retain 1-parent commit even with Merge prefix:\n%s", outSingle)
	}
}

func TestAgySkipsGitLogSpawnWithoutCodeGraph(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX wrapper script test")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "main.go"), "package main\n")
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", "main.go")
	runGitTest(t, dir, "commit", "-m", "feat: initial")
	writeTestFile(t, filepath.Join(dir, "wip.txt"), "dirty\n")

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "git-calls.log")
	wrapper := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexec %q \"$@\"\n", logFile, realGit)
	wrapperPath := filepath.Join(binDir, "git")
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	opts := DefaultOptions()
	opts.Agent = AgentAgy
	opts.GitTimeout = 2 * time.Second

	// 1. Without .codegraph/: AgentAgy spawns git status (for dirty:) and MUST NOT spawn git log.
	outNoCG := Build(context.Background(), dir, opts)
	if !strings.Contains(outNoCG, "  dirty: ?? wip.txt") || strings.Contains(outNoCG, "commits:") {
		t.Fatalf("unexpected agy snapshot without codegraph:\n%s", outNoCG)
	}
	rawCalls, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("expected git wrapper log: %v", err)
	}
	callsNoCG := string(rawCalls)
	if !strings.Contains(callsNoCG, " status --porcelain=v1") {
		t.Errorf("expected AgentAgy to invoke git status, got calls:\n%s", callsNoCG)
	}
	if strings.Contains(callsNoCG, " log ") {
		t.Errorf("AgentAgy without .codegraph/ must NOT spawn git log, got calls:\n%s", callsNoCG)
	}

	// 2. With .codegraph/: AgentAgy spawns lightweight `git log -n 1 --format=%h %ct` (not -n 6)
	//    to evaluate codegraph freshness, while still omitting commits: from output.
	if err := os.WriteFile(logFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, ".codegraph", "codegraph.db")
	writeTestFile(t, dbPath, "sqlite-data")
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(dbPath, future, future); err != nil {
		t.Fatal(err)
	}

	outWithCG := Build(context.Background(), dir, opts)
	if !strings.Contains(outWithCG, "codegraph: ready\n") || strings.Contains(outWithCG, "commits:") {
		t.Fatalf("unexpected agy snapshot with codegraph:\n%s", outWithCG)
	}
	rawCallsCG, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("expected git wrapper log with codegraph: %v", err)
	}
	callsWithCG := string(rawCallsCG)
	if !strings.Contains(callsWithCG, " log -n 1 --format=%h %ct") {
		t.Errorf("expected AgentAgy with .codegraph/ to spawn lightweight git log -n 1, got calls:\n%s", callsWithCG)
	}
	if strings.Contains(callsWithCG, " log -n 6 ") {
		t.Errorf("AgentAgy with .codegraph/ must not spawn full git log -n 6, got calls:\n%s", callsWithCG)
	}
}
