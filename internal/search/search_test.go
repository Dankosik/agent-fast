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
		"branch -D main",
		"branch new-branch",
		"tag v1.0.0",
		"remote add origin https://evil",
		"log -c core.pager=sh",
		"diff --ext-diff",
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
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")

	// Create a stash entry so stash list / stash show return real content.
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() { println(\"hi\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("stash", "push", "-m", "wip-stash")

	cases := []struct {
		query string
		want  string
	}{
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
