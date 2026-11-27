package search

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	}
	for _, pat := range badQueries {
		_, err := runReadOnlyGit(context.Background(), pat, dir)
		if err == nil {
			t.Errorf("expected git query %q to be rejected", pat)
		}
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
