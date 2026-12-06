package snapshot

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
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
	writeTestFile(t, filepath.Join(dir, "Dockerfile"), "FROM scratch\n")
	writeTestFile(t, filepath.Join(dir, "LICENSE"), "MIT\n")
	writeTestFile(t, filepath.Join(dir, "Cargo.lock"), "# lock\n")
	writeTestFile(t, filepath.Join(dir, ".gitignore"), "target/\n")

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
		"[Workspace Snapshot (at session start)]",
		"git: main @",
		"initial commit",
		"codegraph: ready",
		"go: example.com/demo (go 1.24)",
		"rust: cargo workspace [crates/api, crates/auth]",
		"node: pnpm (workspace: web) | scripts: build, test",
		"tools: mise.toml, justfile, Makefile (build, test), ci (2 workflows)",
		"docs: README.md, AGENTS.md, docs/ (1), plans/ (1), .agents/skills/ (1)",
		"cmd/ [app/]",
		"  Dockerfile",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("snapshot missing %q:\n%s", want, out)
		}
	}
	if treeIdx := strings.Index(out, "\ntree:\n"); treeIdx >= 0 {
		treePart := out[treeIdx:]
		for _, dup := range []string{
			"node_modules", "README.md", "AGENTS.md",
			"Cargo.toml", "Cargo.lock", "Makefile", "go.mod", "justfile", "mise.toml",
			"package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml",
			"LICENSE", ".gitignore",
			"docs/", "plans/", ".github/", ".agents/",
		} {
			if strings.Contains(treePart, dup) {
				t.Errorf("tree section should omit boilerplate or already-surfaced %q:\n%s", dup, out)
			}
		}
	} else {
		t.Errorf("expected tree section:\n%s", out)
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

	// Codex gets full dirty list, commits, CLAUDE.md, and omits preloaded AGENTS.md.
	for _, want := range []string{"  dirty: ?? wip.txt", "commits:", "feat: delta work", "CLAUDE.md"} {
		if !strings.Contains(codexOut, want) {
			t.Errorf("codex snapshot missing %q:\n%s", want, codexOut)
		}
	}
	if strings.Contains(codexOut, "AGENTS.md") {
		t.Errorf("codex snapshot should omit natively preloaded AGENTS.md:\n%s", codexOut)
	}

	// Claude skips git status (native #gitStatus), omits dirty/commits/AGENTS.md/CLAUDE.md,
	// and still provides pure-Go @sha, vs base diffstat, and delta docs.
	for _, want := range []string{
		"git: feat/delta @",
		"  vs main: +1/-0 commits, 1 file (+1/-0)",
		"docs: README.md, docs/ (1)",
	} {
		if !strings.Contains(claudeOut, want) {
			t.Errorf("claude snapshot missing %q:\n%s", want, claudeOut)
		}
	}
	for _, forbid := range []string{"see gitStatus", "  dirty:", "commits:", "AGENTS.md", "CLAUDE.md"} {
		if strings.Contains(claudeOut, forbid) {
			t.Errorf("claude snapshot should omit %q:\n%s", forbid, claudeOut)
		}
	}
}

func TestAgyDeltaOmissionsDocsTreeAndCodeGraph(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Repo\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), "# Agents\n")
	writeTestFile(t, filepath.Join(dir, "GEMINI.md"), "# Gemini\n")
	writeTestFile(t, filepath.Join(dir, "CLAUDE.md"), "# Claude\n")
	writeTestFile(t, filepath.Join(dir, "ARCHITECTURE.md"), "# Arch\n")
	writeTestFile(t, filepath.Join(dir, "Makefile"), "test:\n\tgo test\n")
	writeTestFile(t, filepath.Join(dir, "docs", "guide.md"), "# Guide\n")
	writeTestFile(t, filepath.Join(dir, "src", "main.go"), "package main\n")
	writeTestFile(t, filepath.Join(dir, ".github", "workflows", "ci.yml"), "name: ci\n")
	writeTestFile(t, filepath.Join(dir, ".agents", "skills", "s1", "SKILL.md"), "# Skill\n")
	writeTestFile(t, filepath.Join(dir, ".claude", "settings.json"), "{}\n")
	writeTestFile(t, filepath.Join(dir, ".codex", "config.toml"), "")

	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", ".")
	runGitTest(t, dir, "commit", "-m", "initial commit")
	runGitTest(t, dir, "checkout", "-b", "feat/agy-delta")
	writeTestFile(t, filepath.Join(dir, "src", "extra.go"), "package main\n")
	runGitTest(t, dir, "add", "src/extra.go")
	runGitTest(t, dir, "commit", "-m", "feat: agy delta commit")
	writeTestFile(t, filepath.Join(dir, "wip.txt"), "dirty\n")

	agyOpts := DefaultOptions()
	agyOpts.Agent = AgentAgy
	agyOpts.GitTimeout = 2 * time.Second

	agyOut1 := Build(context.Background(), dir, agyOpts)
	agyOut2 := Build(context.Background(), dir, agyOpts)
	if agyOut1 != agyOut2 {
		t.Fatalf("agy snapshot is not deterministic:\n--- 1 ---\n%s\n--- 2 ---\n%s", agyOut1, agyOut2)
	}
	if len(agyOut1) > 1500 {
		t.Fatalf("agy snapshot exceeded 1500 B: %d\n%s", len(agyOut1), agyOut1)
	}

	// AgentAgy keeps git status/dirty, vs base diffstat, CLAUDE.md, README.md, docs/, ARCHITECTURE.md,
	// while omitting commits:, AGENTS.md, GEMINI.md, and dotdirs:.
	for _, want := range []string{
		"git: feat/agy-delta @",
		"(1 dirty)",
		"  vs main: +1/-0 commits, 1 file (+1/-0)",
		"  dirty: ?? wip.txt",
		"codegraph: none",
		"docs: README.md, CLAUDE.md, docs/ (1), .agents/skills/ (1)",
		"ARCHITECTURE.md",
		"  src/ [extra.go, main.go]",
	} {
		if !strings.Contains(agyOut1, want) {
			t.Errorf("agy snapshot missing %q:\n%s", want, agyOut1)
		}
	}
	for _, forbid := range []string{
		"commits:", "feat: agy delta commit", "AGENTS.md", "GEMINI.md",
		"dotdirs:", ".claude/", ".codex/",
	} {
		if strings.Contains(agyOut1, forbid) {
			t.Errorf("agy snapshot should omit %q:\n%s", forbid, agyOut1)
		}
	}

	// formatHeaderGit must also suppress commits: on AgentAgy even if commits are passed directly.
	directHeader := formatHeaderGit(dir, gitProbeResult{
		meta:     &gitMeta{headBranch: "main"},
		statusOK: true,
		headSHA:  "abc1234",
		dirty:    []string{"M main.go"},
		commits:  []commitEntry{{sha: "abc1234", subject: "should not appear on agy"}},
	}, agyOpts, 519)
	if !strings.Contains(directHeader, "  dirty: M main.go") || strings.Contains(directHeader, "commits:") || strings.Contains(directHeader, "should not appear on agy") {
		t.Fatalf("formatHeaderGit(AgentAgy) must keep dirty and omit commits:\n%s", directHeader)
	}

	// With .codegraph/ present, AgentAgy still accurately detects ready vs stale while omitting commits:.
	dbPath := filepath.Join(dir, ".codegraph", "codegraph.db")
	writeTestFile(t, dbPath, "sqlite-bytes")
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(dbPath, future, future); err != nil {
		t.Fatal(err)
	}
	agyReady := Build(context.Background(), dir, agyOpts)
	if !strings.Contains(agyReady, "codegraph: ready\n") {
		t.Errorf("agy snapshot with fresh .codegraph should report ready:\n%s", agyReady)
	}
	if strings.Contains(agyReady, "commits:") || strings.Contains(agyReady, "feat: agy delta commit") {
		t.Errorf("agy snapshot with .codegraph must still omit commits:\n%s", agyReady)
	}

	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dbPath, past, past); err != nil {
		t.Fatal(err)
	}
	agyStale := Build(context.Background(), dir, agyOpts)
	if !strings.Contains(agyStale, "codegraph: stale (run 'codegraph sync' or use rg)\n") {
		t.Errorf("agy snapshot with stale .codegraph should report stale:\n%s", agyStale)
	}
	if strings.Contains(agyStale, "commits:") {
		t.Errorf("agy snapshot with stale .codegraph must still omit commits:\n%s", agyStale)
	}

	// Other non-Claude agents keep commits: intact.
	for _, ag := range []AgentFormat{AgentPlain, AgentCodex, AgentCursor, AgentGemini, AgentOpenCode, AgentQwen} {
		opts := DefaultOptions()
		opts.Agent = ag
		opts.GitTimeout = 2 * time.Second
		out := Build(context.Background(), dir, opts)
		if !strings.Contains(out, "commits:") || !strings.Contains(out, "feat: agy delta commit") {
			t.Errorf("%s snapshot must retain commits:\n%s", ag, out)
		}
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

	// Under isolated-$HOME profiles, both the profile $HOME and real OS account home must be unsafe.
	isolatedHome := t.TempDir()
	t.Setenv("HOME", isolatedHome)
	if !IsUnsafeWorkspaceDir(isolatedHome) {
		t.Fatalf("expected isolated $HOME (%s) to be unsafe", isolatedHome)
	}
	if u, err := user.Current(); err == nil && u != nil && u.HomeDir != "" {
		if !IsUnsafeWorkspaceDir(u.HomeDir) {
			t.Fatalf("expected OS account home (%s) to remain unsafe when $HOME is overridden", u.HomeDir)
		}
	}
	if IsUnsafeWorkspaceDir(t.TempDir()) {
		t.Fatal("expected temp project dir to remain safe under isolated $HOME")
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
		{
			line:     "tools: mise.toml (cargo-nextest, cargo-deny)",
			maxBytes: 24,
			want:     "tools: mise.toml...",
		},
		{
			line:     "tools: a(b(c))defg",
			maxBytes: 16,
			want:     "tools: a(b...)...",
		},
	}
	for _, tc := range cases {
		got := trimListLine(tc.line, tc.maxBytes)
		if len(got) > tc.maxBytes {
			t.Errorf("trimListLine(%q, %d) exceeded maxBytes (%d): %q", tc.line, tc.maxBytes, len(got), got)
		}
		if got != tc.want && tc.line != "tools: a(b(c))defg" {
			t.Errorf("trimListLine(%q, %d) = %q, want %q", tc.line, tc.maxBytes, got, tc.want)
		}
		if strings.Count(got, "(") != strings.Count(got, ")") || strings.Count(got, "[") != strings.Count(got, "]") {
			t.Errorf("trimListLine(%q, %d) left unbalanced delimiters: %q", tc.line, tc.maxBytes, got)
		}
	}

	// formatMetaDocs should drop lines whose first token gets chopped mid-word (e.g. "tools: Makefil...").
	tightMeta := formatMetaDocs("codegraph: none", []string{"go: subdirs [common/, api/]"}, "tools: Makefile (print-version, all)", "docs: README.md, docs/ (5)", 85)
	if strings.Contains(tightMeta, "Makefil...") || strings.Contains(tightMeta, "REA...") {
		t.Fatalf("formatMetaDocs emitted chopped first-token garbage:\n%s", tightMeta)
	}
}

func TestTreeDeduplicationEdgeCases(t *testing.T) {
	// 1. .github/ and .agents/ with extra non-CI/non-skills children are preserved in tree:.
	repo := t.TempDir()
	writeTestFile(t, filepath.Join(repo, "src", "lib.rs"), "pub fn x() {}\n")
	writeTestFile(t, filepath.Join(repo, "Cargo.toml"), "[package]\nname = \"demo\"\nedition = \"2024\"\n")
	writeTestFile(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), "name: ci\n")
	writeTestFile(t, filepath.Join(repo, ".github", "CODEOWNERS"), "* @team\n")
	writeTestFile(t, filepath.Join(repo, ".agents", "skills", "s1", "SKILL.md"), "# s\n")
	writeTestFile(t, filepath.Join(repo, ".agents", "rules", "r1.md"), "# r\n")
	writeTestFile(t, filepath.Join(repo, "docs", "arch.md"), "# arch\n")
	writeTestFile(t, filepath.Join(repo, "specs", "s1.md"), "# spec\n")

	out := Build(context.Background(), repo, DefaultOptions())
	treeIdx := strings.Index(out, "\ntree:\n")
	if treeIdx < 0 {
		t.Fatalf("expected tree section:\n%s", out)
	}
	treePart := out[treeIdx:]
	for _, want := range []string{"rust: demo (edition 2024)", "docs: docs/ (1), specs/ (1), .agents/skills/ (1)"} {
		if !strings.Contains(out, want) {
			t.Errorf("snapshot missing %q:\n%s", want, out)
		}
	}
	for _, wantTree := range []string{".github/ [workflows/, CODEOWNERS]", ".agents/ [rules/, skills/]", "src/ [lib.rs]"} {
		if !strings.Contains(treePart, wantTree) {
			t.Errorf("tree should preserve multi-child dotdir or code dir %q:\n%s", wantTree, out)
		}
	}
	for _, forbidTree := range []string{"docs/", "specs/", "Cargo.toml"} {
		if strings.Contains(treePart, forbidTree) {
			t.Errorf("tree should deduplicate surfaced %q:\n%s", forbidTree, out)
		}
	}

	// 2. Pure-docs repository preserves docs/ in tree: when dropping it would leave tree: empty.
	docsOnly := t.TempDir()
	writeTestFile(t, filepath.Join(docsOnly, "README.md"), "# Handbook\n")
	writeTestFile(t, filepath.Join(docsOnly, "docs", "onboarding.md"), "# Hi\n")
	writeTestFile(t, filepath.Join(docsOnly, "docs", "runbook.md"), "# Ops\n")

	docsOut := Build(context.Background(), docsOnly, DefaultOptions())
	if !strings.Contains(docsOut, "docs: README.md, docs/ (2)") {
		t.Fatalf("expected docs: line in pure-docs repo:\n%s", docsOut)
	}
	if !strings.Contains(docsOut, "tree:\n  docs/ [onboarding.md, runbook.md]") {
		t.Fatalf("pure-docs repo should retain docs/ in tree: instead of dropping tree:\n%s", docsOut)
	}

	// 3. When metaDocs omitted a tool/doc item (e.g. tight budget truncation), tree keeps it.
	rawTree := treeInfo{
		dirs: []treeDirEntry{
			{name: "src", children: []string{"main.go"}},
			{name: "docs", children: []string{"guide.md"}},
			{name: "specs", children: []string{"v1.md"}},
		},
		files: []string{"Makefile", "go.mod", "install.sh"},
	}
	deduped := dedupeTreeWithMeta(rawTree, "go: example.com/x\ndocs: docs/ (1)...")
	rendered := formatTree(deduped, 600, false)
	for _, want := range []string{"  src/ [main.go]", "  specs/ [v1.md]", "Makefile, install.sh"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("tree should keep items absent from metaDocs (%q):\n%s", want, rendered)
		}
	}
	for _, forbid := range []string{"  docs/", "go.mod"} {
		if strings.Contains(rendered, forbid) {
			t.Errorf("tree should drop items present in metaDocs (%q):\n%s", forbid, rendered)
		}
	}
}
