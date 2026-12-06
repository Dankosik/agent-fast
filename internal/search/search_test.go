package search

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Dankosik/agent-fast/internal/budget"
)

func TestBatchSearchMixedQueries(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "auth", "token.go"), []byte("package auth\n\nfunc VerifyToken(s string) bool {\n\treturn s != \"\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Demo\nVerifyToken docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Init git so git query works
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-m", "init")

	res := Run(context.Background(), Input{
		Cwd: dir,
		Queries: []Query{
			{Type: "text", Pattern: "VerifyToken", OutputMode: "files_with_matches"},
			{Type: "regex", Pattern: `func\s+Verify\w+`, Glob: "*.go"},
			{Type: "glob", Pattern: "**/*.go"},
			{Type: "fuzzy", Pattern: "auth tok"},
			{Type: "git", Pattern: "log -n 1 --oneline"},
		},
	}, "")

	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	for _, want := range []string{
		"pkg/auth/token.go",
		"README.md",
		"func VerifyToken",
		"init",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("expected %q in output:\n%s", want, res.Text)
		}
	}
}

func TestReadOnlyGitSecurity(t *testing.T) {
	dir := t.TempDir()
	badQueries := []string{
		"commit -m evil",
		"checkout main",
		// branch: mutations and non-list positional args blocked
		"branch -D main",
		"branch -d main",
		"branch new-branch",
		"branch -a new-branch",
		"branch -- new-branch",
		"branch -m old new",
		"branch -M old new",
		"branch -c old new",
		"branch -C old new",
		"branch -f foo",
		"branch --delete foo",
		"branch --move old new",
		"branch --copy old new",
		"branch --force foo",
		"branch --set-upstream-to=origin/main",
		"branch --unset-upstream",
		"branch --edit-description",
		"branch --list -D foo",
		"branch --list --delete foo",
		"branch -l -f foo",
		"branch -aD foo",
		"branch -lf foo",
		"branch --list=foo",
		"tag v1.0.0",
		"remote add origin https://evil",
		"log -c core.pager=sh",
		"diff --ext-diff",
		// grep: outside-repo, pager exec, file read, external helpers, and -c blocked
		"grep --no-index foo",
		"grep --no-ind foo",
		"grep -f /etc/passwd",
		"grep -f/etc/passwd",
		"grep -if /etc/passwd",
		"grep --file /etc/passwd",
		"grep --file=/etc/passwd",
		"grep -O foo",
		"grep -O/bin/sh foo",
		"grep -iO foo",
		"grep --open-files-in-pager foo",
		"grep --open-files-in-pager=sh foo",
		"grep --open-files=sh foo",
		"grep --ext-diff foo",
		"grep --ext-grep foo",
		"grep --textconv foo",
		"grep --textc foo",
		"grep -c foo",
		"grep -ic foo",
		"grep --config core.pager=sh foo",
		"grep --git-dir=/tmp foo",
		// rev-list: global forbidden flags and sparse:path filter blocked
		"rev-list -c core.pager=sh HEAD",
		"rev-list --config core.pager=sh HEAD",
		"rev-list --exec-path=/tmp HEAD",
		"rev-list --git-dir=/tmp HEAD",
		"rev-list --work-tree=/tmp HEAD",
		"rev-list --output=/tmp/evil HEAD",
		"rev-list --ext-diff HEAD",
		"rev-list --textconv HEAD",
		"rev-list --filter=sparse:path=/etc/passwd HEAD",
		"rev-list --filter sparse:path=/etc/passwd HEAD",
		"rev-list --filter=combine:blob:none+sparse:path=foo HEAD",
		"rev-list --filter combine:blob:none+sparse:path=foo HEAD",
		// worktree: only 'list' with strict flags
		"worktree",
		"worktree add ../wt",
		"worktree remove ../wt",
		"worktree prune",
		"worktree move a b",
		"worktree lock a",
		"worktree unlock a",
		"worktree repair",
		"worktree list extra",
		"worktree list --expire=now",
		// stash: only 'list' and 'show' with read-only flags
		"stash",
		"stash push",
		"stash push -m oops",
		"stash pop",
		"stash apply",
		"stash drop",
		"stash drop stash@{0}",
		"stash clear",
		"stash save msg",
		"stash branch new-br",
		"stash create",
		"stash store abc123",
		"stash -u",
		"stash list --output=/tmp/evil",
		"stash list positional",
		"stash list --unknown-flag",
		"stash show drop",
		"stash show --ext-diff",
		"stash show stash@{0} extra",
		// global forbidden flags on new read-only subcommands
		"ls-tree --git-dir=/tmp HEAD",
		"merge-base -c core.pager=sh HEAD HEAD",
	}
	for _, pat := range badQueries {
		_, err := runReadOnlyGit(context.Background(), pat, dir)
		if err == nil {
			t.Errorf("expected git query %q to be rejected", pat)
		}
	}

	// Ensure user global grep.fallbackToNoIndex=true cannot turn git grep into --no-index outside a git repo.
	if err := os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("SECRET_OUTSIDE_REPO\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(cfgPath, []byte("[grep]\n\tfallbackToNoIndex = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfgPath)
	if out, err := runReadOnlyGit(context.Background(), "grep SECRET_OUTSIDE_REPO", dir); err == nil {
		t.Errorf("expected git grep outside git repo to fail even with grep.fallbackToNoIndex=true, got: %q", out)
	}
}

func TestReadOnlyGitExpandedAllowlist(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("init", "-b", "main")
	// Configure an external diff command to verify rev-list/diff/show neutralize it.
	runGit("config", "diff.external", "/bin/false")
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")

	// Create branches for branch --list glob tests and rev-list comparisons.
	runGit("branch", "feat/perf-opt")
	runGit("branch", "fix/login")

	// Create a stash entry so stash list / stash show return real content.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() { println(\"hi\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("stash", "push", "-m", "wip-stash")

	cases := []struct {
		query string
		want  string
	}{
		{"branch -a --list '*perf*'", "feat/perf-opt"},
		{"branch -l '*perf*'", "feat/perf-opt"},
		{"branch -al '*perf*'", "feat/perf-opt"},
		{"branch --list -- '*perf*'", "feat/perf-opt"},
		{"branch --format '%(refname:short)' --list '*perf*'", "feat/perf-opt"},
		{"grep -n main", "main.go:1:package main"},
		{"grep -i -e MAIN", "main.go:package main"},
		{"grep -efunc", "func main()"},
		{"grep --count main", "main.go:2"},
		{"grep --files-with-matches main", "main.go"},
		{"grep -n -C2 func", "package main"},
		{"rev-list --count HEAD", "1"},
		{"rev-list -n 1 HEAD", ""},
		{"rev-list --left-right --count main...feat/perf-opt", "0\t0"},
		{"rev-list --oneline -n 1 HEAD", "initial commit"},
		{"worktree list", "main"},
		{"worktree list --porcelain", "branch refs/heads/main"},
		{"worktree list -v", "main"},
		{"stash list", "wip-stash"},
		{"stash list -n 5 --oneline", "wip-stash"},
		{"stash list --stat --date=short", "main.go"},
		{"stash list --format=%gd:%s", "stash@{0}"},
		{"stash list --pretty=oneline", "wip-stash"},
		{"stash show", "main.go"},
		{"stash show --stat stash@{0}", "main.go"},
		{"stash show -p", `println("hi")`},
		{"ls-tree HEAD", "main.go"},
		{"ls-tree -r --name-only HEAD", "main.go"},
		{"merge-base HEAD HEAD", ""},
	}

	for _, tc := range cases {
		out, err := runReadOnlyGit(context.Background(), tc.query, dir)
		if err != nil {
			t.Errorf("git %q unexpected error: %v", tc.query, err)
			continue
		}
		if tc.want != "" && !strings.Contains(out, tc.want) {
			t.Errorf("git %q missing %q in output:\n%s", tc.query, tc.want, out)
		}
		if tc.want == "" && strings.TrimSpace(out) == "" {
			t.Errorf("git %q expected non-empty output", tc.query)
		}
	}

	// Verify branch --list glob actually filtered out non-matching branches.
	out, err := runReadOnlyGit(context.Background(), "branch -a --list '*perf*'", dir)
	if err != nil {
		t.Fatalf("branch --list failed: %v", err)
	}
	if strings.Contains(out, "fix/login") {
		t.Errorf("branch -a --list '*perf*' unexpectedly included fix/login:\n%s", out)
	}

	// Verify git grep with zero matches returns cleanly (not exit status 1 error).
	noMatchRes := Run(context.Background(), Input{
		Cwd:     dir,
		Queries: []Query{{Type: "git", Pattern: "grep DEFINITELY_ABSENT_XYZ_999"}},
	}, "")
	if noMatchRes.IsError {
		t.Fatalf("git grep with zero matches should not error, got:\n%s", noMatchRes.Text)
	}
	if !strings.Contains(noMatchRes.Text, "(no matches)") {
		t.Errorf("expected (no matches) for empty git grep, got:\n%s", noMatchRes.Text)
	}
}

func TestCompactGitDiffPreservesAllFilesAndStats(t *testing.T) {
	// Build a synthetic >25 KB multi-file diff with additions, deletions,
	// a rename, a space-in-path file, a binary file, and UTF-8 content.
	var diff strings.Builder
	const numTextFiles = 10
	for i := 0; i < numTextFiles; i++ {
		path := fmt.Sprintf("pkg/mod%02d/handler_%02d.go", i, i)
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n", path, path)
		diff.WriteString("index 1111111..2222222 100644\n")
		fmt.Fprintf(&diff, "--- a/%s\n", path)
		fmt.Fprintf(&diff, "+++ b/%s\n", path)
		diff.WriteString("@@ -1,4 +1,35 @@\n")
		diff.WriteString(" package mod\n")
		diff.WriteString("-oldLine1()\n")
		diff.WriteString("-oldLine2()\n")
		for line := 0; line < 30+i; line++ {
			fmt.Fprintf(&diff, "+// added line %d for file %d: кириллица %s\n", line, i, strings.Repeat("x", 50))
		}
	}
	// Rename file
	diff.WriteString("diff --git a/old/legacy.go b/new/modern.go\n")
	diff.WriteString("similarity index 90%\nrename from old/legacy.go\nrename to new/modern.go\n")
	diff.WriteString("--- a/old/legacy.go\n+++ b/new/modern.go\n@@ -1,2 +1,3 @@\n-old\n+new1\n+new2\n")
	// Binary file
	diff.WriteString("diff --git a/assets/logo.png b/assets/logo.png\n")
	diff.WriteString("index 0000000..3333333 100644\nBinary files a/assets/logo.png and b/assets/logo.png differ\n")

	raw := diff.String()
	if len(raw) < 25000 {
		t.Fatalf("test fixture too small: %d bytes (want >= 25000)", len(raw))
	}

	out := compactGitDiff(raw, budget.DefaultInlineMaxBytes)
	if len(out) > budget.DefaultInlineMaxBytes {
		t.Fatalf("compactGitDiff exceeded cap: %d > %d", len(out), budget.DefaultInlineMaxBytes)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("compactGitDiff produced invalid UTF-8")
	}
	if !strings.HasPrefix(out, "[diff summary: 12 files]\n") {
		t.Fatalf("expected [diff summary: 12 files] header, got:\n%s", out[:min(200, len(out))])
	}
	for i := 0; i < numTextFiles; i++ {
		want := fmt.Sprintf("  pkg/mod%02d/handler_%02d.go (+%d/-2)", i, i, 30+i)
		if !strings.Contains(out, want) {
			t.Errorf("missing file stat %q in compacted diff:\n%s", want, out[:min(1200, len(out))])
		}
	}
	for _, want := range []string{
		"  old/legacy.go -> new/modern.go (+2/-1)",
		"  assets/logo.png (binary)",
		"... [truncated:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in compacted diff", want)
		}
	}

	// Small diff under budget should be returned untouched.
	small := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n"
	if got := compactGitDiff(small, 500); got != small {
		t.Fatalf("small diff should remain unchanged, got: %q", got)
	}

	// Non-diff text (e.g. git diff --stat) falls back to TruncateUTF8 without panic.
	nonDiff := strings.Repeat("some plain output line\n", 1000)
	if got := compactGitDiff(nonDiff, 400); len(got) > 400 || strings.Contains(got, "[diff summary:") {
		t.Fatalf("unexpected non-diff compaction: len=%d", len(got))
	}
}

func TestCompactGitDiffCapsSummaryOnHugeFileCount(t *testing.T) {
	var diff strings.Builder
	for i := 0; i < 250; i++ {
		path := fmt.Sprintf("crates/service_%03d/src/very_long_module_name_%03d.rs", i, i)
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1 +1,3 @@\n-old\n+new1\n+new2\n+new3\n", path, path, path, path)
	}
	out := compactGitDiff(diff.String(), 4000)
	if len(out) > 4000 {
		t.Fatalf("exceeded 4000 bytes: %d", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatalf("invalid UTF-8")
	}
	if !strings.Contains(out, "[diff summary: 250 files]") {
		t.Fatalf("missing header:\n%s", out[:min(200, len(out))])
	}
	if !strings.Contains(out, "more files)") {
		t.Fatalf("expected capped summary notice for 250 files:\n%s", out[:min(1600, len(out))])
	}
	// Summary should stay within ~35% of 4000 bytes (1400 bytes), leaving body content after \n\n.
	parts := strings.SplitN(out, "\n\n", 2)
	if len(parts) != 2 || len(parts[0]) > 1400 || !strings.HasPrefix(parts[1], "diff --git ") {
		t.Fatalf("summary/body split out of bounds: parts=%d summaryLen=%d", len(parts), len(parts[0]))
	}
}

func TestBatchSearchLargeGitDiffEndToEnd(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	runGit("init", "-b", "main")
	// Configure an external diff command to verify --no-ext-diff neutralizes it.
	runGit("config", "diff.external", "/bin/false")
	const fileCount = 12
	for i := 0; i < fileCount; i++ {
		rel := filepath.Join("pkg", fmt.Sprintf("f%02d.go", i))
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		initial := fmt.Sprintf("package pkg\n\nconst Marker%02d = \"v1\"\n", i)
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")

	// Modify all 12 files to produce >25 KB of git diff output.
	for i := 0; i < fileCount; i++ {
		rel := filepath.Join("pkg", fmt.Sprintf("f%02d.go", i))
		var b strings.Builder
		fmt.Fprintf(&b, "package pkg\n\nconst Marker%02d = \"v2\"\n", i)
		for line := 0; line < 35; line++ {
			fmt.Fprintf(&b, "// payload line %02d for f%02d: %s\n", line, i, strings.Repeat("a", 50))
		}
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res := Run(context.Background(), Input{
		Cwd: dir,
		Queries: []Query{
			{Type: "text", Pattern: `Marker00`, OutputMode: "files_with_matches"},
			{Type: "git", Pattern: "diff"},
		},
	}, "")

	if res.IsError {
		t.Fatalf("unexpected error:\n%s", res.Text)
	}
	if len(res.Text) > budget.DefaultInlineMaxBytes {
		t.Fatalf("response exceeded DefaultInlineMaxBytes: %d > %d", len(res.Text), budget.DefaultInlineMaxBytes)
	}
	if !utf8.ValidString(res.Text) {
		t.Fatalf("response is not valid UTF-8")
	}
	if !strings.Contains(res.Text, "=== [1] text: Marker00 ===\npkg/f00.go") {
		t.Fatalf("small text query should remain intact:\n%s", res.Text[:min(400, len(res.Text))])
	}
	if !strings.Contains(res.Text, fmt.Sprintf("[diff summary: %d files]", fileCount)) {
		t.Fatalf("expected diff summary header in output:\n%s", res.Text[:min(800, len(res.Text))])
	}
	// Every single file (including f11.go at the very end) must appear with exact (+36/-1) counts!
	for i := 0; i < fileCount; i++ {
		want := fmt.Sprintf("  pkg/f%02d.go (+36/-1)", i)
		if !strings.Contains(res.Text, want) {
			t.Errorf("missing %q in compacted batch_search output:\n%s", want, res.Text[:min(1200, len(res.Text))])
		}
	}

	// Commit and verify `git show HEAD` also compacts cleanly.
	runGit("add", ".")
	runGit("commit", "-m", "big change")
	showRes := Run(context.Background(), Input{
		Cwd: dir,
		Queries: []Query{
			{Type: "git", Pattern: "show HEAD"},
		},
	}, "")
	if showRes.IsError {
		t.Fatalf("git show HEAD unexpected error:\n%s", showRes.Text)
	}
	if len(showRes.Text) > budget.DefaultInlineMaxBytes {
		t.Fatalf("git show exceeded cap: %d > %d", len(showRes.Text), budget.DefaultInlineMaxBytes)
	}
	if !strings.Contains(showRes.Text, fmt.Sprintf("[diff summary: %d files]", fileCount)) || !strings.Contains(showRes.Text, "  pkg/f11.go (+36/-1)") {
		t.Fatalf("git show HEAD missing diff summary or final file:\n%s", showRes.Text[:min(1000, len(showRes.Text))])
	}
}

func TestRefusesUnsafeHomeFallback(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	res := Run(context.Background(), Input{
		Queries: []Query{{Type: "text", Pattern: "foo"}},
	}, home)
	if !res.IsError || !strings.Contains(res.Text, "refusing to scan") {
		t.Fatalf("expected safe refusal for $HOME fallback, got: %+v", res)
	}
}

func TestGitQueryWithFilePathTarget(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "auth", "token.go"), []byte("package auth\n\nfunc VerifyToken() bool { return true }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-m", "add auth token")

	// Passing a nested file path or root file path in q.Path must not crash with "not a directory".
	res := Run(context.Background(), Input{
		Cwd: dir,
		Queries: []Query{
			{Type: "git", Path: "pkg/auth/token.go", Pattern: "log -n 1 --oneline"},
			{Type: "git", Path: "pkg/auth/token.go", Pattern: "grep -n VerifyToken"},
			{Type: "git", Path: "README.md", Pattern: "rev-list --count HEAD"},
		},
	}, "")
	if res.IsError {
		t.Fatalf("unexpected error when passing file path to git query:\n%s", res.Text)
	}
	if strings.Contains(res.Text, "not a directory") {
		t.Fatalf("git query crashed with 'not a directory':\n%s", res.Text)
	}
	for _, want := range []string{"add auth token", "VerifyToken", "\n1"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("expected %q in output:\n%s", want, res.Text)
		}
	}

	// Non-existent path must still return a clean "path not found" error.
	missingRes := Run(context.Background(), Input{
		Cwd:     dir,
		Queries: []Query{{Type: "git", Path: "pkg/auth/missing.go", Pattern: "log -n 1 --oneline"}},
	}, "")
	if !missingRes.IsError || !strings.Contains(missingRes.Text, "path not found") {
		t.Fatalf("expected clean 'path not found' error for missing file path, got: %+v", missingRes)
	}
}

func TestServerSideClamping(t *testing.T) {
	dir := t.TempDir()

	// 1. contextLines clamping (0..10): 30 numbered lines with needle at line 15.
	var ctxBuf strings.Builder
	for i := 1; i <= 30; i++ {
		if i == 15 {
			fmt.Fprintf(&ctxBuf, "line%02d NEEDLE_CTX\n", i)
		} else {
			fmt.Fprintf(&ctxBuf, "line%02d filler\n", i)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ctx.txt"), []byte(ctxBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// contextLines=25 must clamp to 10 (never error).
	highCtx := Run(context.Background(), Input{
		Cwd:     dir,
		Queries: []Query{{Type: "text", Path: "ctx.txt", Pattern: "NEEDLE_CTX", ContextLines: 25}},
	}, "")
	if highCtx.IsError {
		t.Fatalf("contextLines=25 should clamp cleanly, got error:\n%s", highCtx.Text)
	}
	for _, want := range []string{"line05", "line15", "line25"} {
		if !strings.Contains(highCtx.Text, want) {
			t.Errorf("expected %q within clamped 10-line window:\n%s", want, highCtx.Text)
		}
	}
	for _, reject := range []string{"line04", "line26"} {
		if strings.Contains(highCtx.Text, reject) {
			t.Errorf("unexpected %q outside clamped 10-line window:\n%s", reject, highCtx.Text)
		}
	}

	// contextLines=-5 must clamp to 0 (never error).
	negCtx := Run(context.Background(), Input{
		Cwd:     dir,
		Queries: []Query{{Type: "text", Path: "ctx.txt", Pattern: "NEEDLE_CTX", ContextLines: -5}},
	}, "")
	if negCtx.IsError {
		t.Fatalf("contextLines=-5 should clamp cleanly, got error:\n%s", negCtx.Text)
	}
	if !strings.Contains(negCtx.Text, "line15") || strings.Contains(negCtx.Text, "line14") || strings.Contains(negCtx.Text, "line16") {
		t.Errorf("expected only line15 with clamped contextLines=0, got:\n%s", negCtx.Text)
	}

	// 2. maxResults clamping (1..200; <=0 defaults to 40) & maxChars clamping (500..8800).
	var bigBuf strings.Builder
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&bigBuf, "ROW_%03d MATCH_MANY %s\n", i, strings.Repeat("x", 40))
	}
	if err := os.WriteFile(filepath.Join(dir, "many.txt"), []byte(bigBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// maxResults=999 clamps to 200; maxChars=50000 clamps to DefaultInlineMaxBytes (8800).
	highMaxRes := Run(context.Background(), Input{
		Cwd:      dir,
		MaxChars: 50000,
		Queries:  []Query{{Type: "text", Path: "many.txt", Pattern: "MATCH_MANY", MaxResults: 999}},
	}, "")
	if highMaxRes.IsError {
		t.Fatalf("maxResults=999/maxChars=50000 should clamp cleanly, got error:\n%s", highMaxRes.Text)
	}
	if len(highMaxRes.Text) > budget.DefaultInlineMaxBytes {
		t.Fatalf("maxChars=50000 was not clamped to %d: got %d bytes", budget.DefaultInlineMaxBytes, len(highMaxRes.Text))
	}

	// Short lines so 200 matches fit under 8800 bytes and show the [capped at maxResults=200] footer.
	var shortBuf strings.Builder
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&shortBuf, "R%03d M\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "short.txt"), []byte(shortBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	cap200 := Run(context.Background(), Input{
		Cwd:     dir,
		Queries: []Query{{Type: "text", Path: "short.txt", Pattern: " M", MaxResults: 999}},
	}, "")
	if cap200.IsError || !strings.Contains(cap200.Text, "[capped at maxResults=200]") {
		t.Fatalf("expected maxResults=999 to clamp to 200, got:\n%s", cap200.Text)
	}
	capDefault := Run(context.Background(), Input{
		Cwd:     dir,
		Queries: []Query{{Type: "text", Path: "short.txt", Pattern: " M", MaxResults: -10}},
	}, "")
	if capDefault.IsError || !strings.Contains(capDefault.Text, "[capped at maxResults=40]") {
		t.Fatalf("expected maxResults=-10 to default to 40, got:\n%s", capDefault.Text)
	}

	// maxChars=100 clamps up to 500 bytes (not truncated at 100).
	lowMaxChars := Run(context.Background(), Input{
		Cwd:      dir,
		MaxChars: 100,
		Queries:  []Query{{Type: "text", Path: "many.txt", Pattern: "MATCH_MANY"}},
	}, "")
	if lowMaxChars.IsError {
		t.Fatalf("maxChars=100 should clamp cleanly, got error:\n%s", lowMaxChars.Text)
	}
	if len(lowMaxChars.Text) > 500 || len(lowMaxChars.Text) <= 100 {
		t.Fatalf("expected maxChars=100 to clamp to 500 bytes, got len=%d", len(lowMaxChars.Text))
	}

	// 3. len(queries) validation (1..20).
	emptyQ := Run(context.Background(), Input{Cwd: dir, Queries: nil}, "")
	if !emptyQ.IsError {
		t.Fatalf("expected error for 0 queries, got: %+v", emptyQ)
	}
	tooMany := make([]Query, MaxQueries+1)
	for i := range tooMany {
		tooMany[i] = Query{Type: "text", Pattern: "NEEDLE_CTX"}
	}
	overQ := Run(context.Background(), Input{Cwd: dir, Queries: tooMany}, "")
	if !overQ.IsError || !strings.Contains(overQ.Text, "at most 20") {
		t.Fatalf("expected error for %d queries, got: %+v", len(tooMany), overQ)
	}
}

func TestGoContentFallbackCappedFooter(t *testing.T) {
	dir := t.TempDir()
	var buf strings.Builder
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&buf, "row %d HIT\n", i)
	}
	target := filepath.Join(dir, "hits.txt")
	if err := os.WriteFile(target, []byte(buf.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// Strictly more matches than maxRes (5 > 3) emits the capped footer.
	cappedOut, err := runGoContentFallback(context.Background(), true, Query{Pattern: "HIT"}, target, dir, "content", true, 0, 3)
	if err != nil {
		t.Fatalf("runGoContentFallback capped error: %v", err)
	}
	if !strings.Contains(cappedOut, "... [capped at maxResults=3]") || strings.Contains(cappedOut, "row 4 HIT") {
		t.Fatalf("expected 3 hits + capped footer, got:\n%s", cappedOut)
	}

	// Exactly maxRes matches (5 == 5) must NOT emit the capped footer.
	exactOut, err := runGoContentFallback(context.Background(), true, Query{Pattern: "HIT"}, target, dir, "content", true, 0, 5)
	if err != nil {
		t.Fatalf("runGoContentFallback exact error: %v", err)
	}
	if strings.Contains(exactOut, "[capped at maxResults=") || !strings.Contains(exactOut, "row 5 HIT") {
		t.Fatalf("expected exact 5 hits without capped footer, got:\n%s", exactOut)
	}
}
