package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExportEnvAndClaudeEnvFileIdempotentAndSafe(t *testing.T) {
	// Include hostile shell metacharacters in workspace path to verify strict POSIX quoting.
	base := t.TempDir()
	hostileDir := filepath.Join(base, "repo'$(id)`uname`")
	venvBin := filepath.Join(hostileDir, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}

	fakeEnv := map[string]string{
		"PATH":  "/usr/bin:/bin",
		"PAGER": "less", // existing non-empty var must NOT be overridden
	}
	lookup := func(k string) (string, bool) {
		v, ok := fakeEnv[k]
		return v, ok
	}

	got := buildExportEnvWithLookup(
		hostileDir,
		lookup,
		"/usr/bin:/bin:/opt/homebrew/bin",
		[][2]string{{"CARGO_HOME", "/real/home/.cargo"}},
	)
	if !strings.HasPrefix(got["PATH"], venvBin+string(os.PathListSeparator)) {
		t.Fatalf("expected repo .venv/bin prepended to PATH, got %q", got["PATH"])
	}
	if got["VIRTUAL_ENV"] != filepath.Join(hostileDir, ".venv") {
		t.Fatalf("unexpected VIRTUAL_ENV: %q", got["VIRTUAL_ENV"])
	}
	if got["CARGO_HOME"] != "/real/home/.cargo" {
		t.Fatalf("expected fallback CARGO_HOME, got %q", got["CARGO_HOME"])
	}
	if got["GIT_PAGER"] != "cat" || got["NO_COLOR"] != "1" {
		t.Fatalf("expected GIT_PAGER=cat and NO_COLOR=1, got %+v", got)
	}
	if _, overridden := got["PAGER"]; overridden {
		t.Fatalf("existing PAGER must not be overridden, got %+v", got)
	}

	// Pre-populate env file WITHOUT a trailing newline to verify clean separation + idempotency.
	envFile := filepath.Join(base, "claude.env")
	if err := os.WriteFile(envFile, []byte("export EXISTING='keep'"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteClaudeEnvFile(envFile, got); err != nil {
		t.Fatalf("WriteClaudeEnvFile failed: %v", err)
	}
	firstRaw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	firstText := string(firstRaw)
	if !strings.Contains(firstText, "export EXISTING='keep'\n# agent-fast:env:start\n") {
		t.Fatalf("missing newline separator before marker:\n%s", firstText)
	}

	// Second call must be a strict no-op (prevents unbounded growth across SessionStart events).
	if err := WriteClaudeEnvFile(envFile, got); err != nil {
		t.Fatalf("second WriteClaudeEnvFile failed: %v", err)
	}
	secondRaw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(secondRaw) != firstText {
		t.Fatalf("WriteClaudeEnvFile was not idempotent:\n--- 1 ---\n%s\n--- 2 ---\n%s", firstText, string(secondRaw))
	}

	// Execute generated file with real /bin/sh to prove metacharacters are NOT evaluated.
	if shPath, err := exec.LookPath("sh"); err == nil {
		cmd := exec.Command(shPath, "-c", fmt.Sprintf(`. %s && printf '%%s|%%s|%%s' "$EXISTING" "$VIRTUAL_ENV" "$GIT_PAGER"`, posixSingleQuote(envFile)))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sourcing generated CLAUDE_ENV_FILE failed: %v\n%s\nfile:\n%s", err, string(out), firstText)
		}
		want := "keep|" + filepath.Join(hostileDir, ".venv") + "|cat"
		if string(out) != want {
			t.Fatalf("sourced env = %q, want %q", string(out), want)
		}
	}
}

func TestMissingCwdFallbackCursorRootAndAntigravitySafety(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/fallback\n\ngo 1.24\n")

	// 1. Claude payload omitting cwd falls back to CLAUDE_PROJECT_DIR.
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	claudeNoCwd := `{"session_id":"s1","hook_event_name":"SessionStart","source":"compact","permission_mode":"default"}`
	gotClaude := RunHook(context.Background(), strings.NewReader(claudeNoCwd), AgentClaude, "", DefaultOptions())
	if !strings.Contains(gotClaude, "[Workspace Snapshot (after compaction)]") || !strings.Contains(gotClaude, "example.com/fallback") {
		t.Fatalf("expected Claude missing-cwd payload to fall back to CLAUDE_PROJECT_DIR, got: %s", gotClaude)
	}

	// 2. Claude payload omitting cwd with unset CLAUDE_PROJECT_DIR falls back to ProcessCwd.
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	optsProc := DefaultOptions()
	optsProc.ProcessCwd = dir
	gotProc := RunHook(context.Background(), strings.NewReader(claudeNoCwd), AgentClaude, "", optsProc)
	if !strings.Contains(gotProc, "example.com/fallback") {
		t.Fatalf("expected Claude missing-cwd payload to fall back to ProcessCwd, got: %s", gotProc)
	}

	// 3. Antigravity payload with empty workspacePaths MUST NOT fall back to ProcessCwd
	//    (because Antigravity runs hook processes inside the plugin directory).
	agyEmpty := `{"conversationId":"c1","workspacePaths":[]}`
	gotAgy := RunHook(context.Background(), strings.NewReader(agyEmpty), AgentAgy, "", optsProc)
	if gotAgy != "{}\n" {
		t.Fatalf("Antigravity empty payload must stay fail-open '{}' without scanning ProcessCwd, got: %q", gotAgy)
	}

	// 4. Cursor singular workspace_root is detected and resolved cleanly.
	cursorPayload := fmt.Sprintf(`{"session_id":"s1","workspace_root":%q,"surface":"cli"}`, dir)
	gotCursor := RunHook(context.Background(), strings.NewReader(cursorPayload), AgentAuto, "", DefaultOptions())
	var cursorResp struct {
		AdditionalContext string `json:"additional_context"`
	}
	if err := json.Unmarshal([]byte(gotCursor), &cursorResp); err != nil {
		t.Fatalf("invalid cursor json: %v\n%s", err, gotCursor)
	}
	if !strings.Contains(cursorResp.AdditionalContext, "example.com/fallback") {
		t.Fatalf("expected cursor singular workspace_root snapshot, got: %s", gotCursor)
	}
}

func TestCursorSubagentStartGateAndSessionStartEnv(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/cursor\n\ngo 1.24\n")
	if err := os.MkdirAll(filepath.Join(dir, ".venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Cursor subagentStart must return {"permission":"allow"} (never additional_context).
	subPayload := fmt.Sprintf(`{"workspace_root":%q,"hook_event_name":"subagentStart","cursor_version":"3.11"}`, dir)
	gotSub := RunHook(context.Background(), strings.NewReader(subPayload), AgentCursor, "", DefaultOptions())
	if gotSub != "{\"permission\":\"allow\"}\n" {
		t.Fatalf("cursor subagentStart = %q, want %q", gotSub, "{\"permission\":\"allow\"}\n")
	}

	// 2. Cursor sessionStart with ExportEnv emits both additional_context and env map.
	t.Setenv("GIT_PAGER", "")
	t.Setenv("PAGER", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("VIRTUAL_ENV", "")
	opts := DefaultOptions()
	opts.ExportEnv = true
	sessPayload := fmt.Sprintf(`{"workspace_root":%q,"hook_event_name":"sessionStart","cursor_version":"3.11"}`, dir)
	gotSess := RunHook(context.Background(), strings.NewReader(sessPayload), AgentCursor, "", opts)
	var parsed struct {
		AdditionalContext string            `json:"additional_context"`
		Env               map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(gotSess), &parsed); err != nil {
		t.Fatalf("invalid cursor sessionStart JSON: %v\n%s", err, gotSess)
	}
	if !strings.Contains(parsed.AdditionalContext, "example.com/cursor") {
		t.Errorf("cursor sessionStart missing snapshot context: %s", gotSess)
	}
	if parsed.Env["GIT_PAGER"] != "cat" || parsed.Env["VIRTUAL_ENV"] != filepath.Join(dir, ".venv") {
		t.Errorf("cursor sessionStart missing expected env exports: %+v", parsed.Env)
	}
}

func TestPostCompactArtifactTrailAndClaudePostCompactEvent(t *testing.T) {
	dir := t.TempDir()
	// Create 9 tracked+untracked files (>6 normal collapse threshold, <=12 post-compact threshold).
	for i := 1; i <= 5; i++ {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("tracked-%d.go", i)), "package p\n")
	}
	runGitTest(t, dir, "init", "-b", "main")
	runGitTest(t, dir, "add", ".")
	runGitTest(t, dir, "commit", "-m", "feat: base")

	// Modify 5 tracked files and add 4 untracked files (= 9 dirty files total).
	for i := 1; i <= 5; i++ {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("tracked-%d.go", i)), "package p\n// edited\n")
	}
	for i := 1; i <= 4; i++ {
		writeTestFile(t, filepath.Join(dir, fmt.Sprintf("untracked-%d.txt", i)), "scratch\n")
	}

	// Normal mode (>6 dirty) aggregates into directory summary.
	normOut := Build(context.Background(), dir, DefaultOptions())
	if !strings.Contains(normOut, "  dirty: 9 files (root)") {
		t.Fatalf("normal mode should aggregate 9 dirty files:\n%s", normOut)
	}

	// PostCompact mode (<=12 dirty) preserves exact Artifact Trail with tracked edits prioritized ahead of untracked.
	pcOpts := DefaultOptions()
	pcOpts.PostCompact = true
	pcOut := Build(context.Background(), dir, pcOpts)
	if !strings.Contains(pcOut, "M tracked-1.go") || !strings.Contains(pcOut, "M tracked-5.go") {
		t.Fatalf("post-compact mode should preserve individual tracked dirty files:\n%s", pcOut)
	}
	trackedIdx := strings.Index(pcOut, "M tracked-1.go")
	untrackedIdx := strings.Index(pcOut, "?? untracked-1.txt")
	if untrackedIdx >= 0 && trackedIdx > untrackedIdx {
		t.Errorf("tracked edits must appear before untracked files in dirty list:\n%s", pcOut)
	}

	// Claude PostCompact hook event echoes PostCompact and includes fresh dirty Artifact Trail.
	payload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"PostCompact","permission_mode":"default"}`, dir)
	gotHook := RunHook(context.Background(), strings.NewReader(payload), AgentClaude, "", DefaultOptions())
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(gotHook), &resp); err != nil {
		t.Fatalf("invalid PostCompact JSON: %v\n%s", err, gotHook)
	}
	if resp.HookSpecificOutput.HookEventName != "PostCompact" {
		t.Fatalf("expected hookEventName=PostCompact, got %q", resp.HookSpecificOutput.HookEventName)
	}
	if !strings.Contains(resp.HookSpecificOutput.AdditionalContext, "[Workspace Snapshot (after compaction)]") ||
		!strings.Contains(resp.HookSpecificOutput.AdditionalContext, "M tracked-1.go") {
		t.Fatalf("Claude PostCompact should include post-compaction header and live Artifact Trail:\n%s", resp.HookSpecificOutput.AdditionalContext)
	}
}

func TestCwdChangedSameRepoSilentAndCrossRepoCompact(t *testing.T) {
	parent := t.TempDir()
	repoA := filepath.Join(parent, "repo-a")
	subA := filepath.Join(repoA, "internal", "sub")
	repoB := filepath.Join(parent, "repo-b")
	writeTestFile(t, filepath.Join(subA, "a.go"), "package sub\n")
	writeTestFile(t, filepath.Join(repoA, "go.mod"), "module example.com/a\n\ngo 1.24\n")
	runGitTest(t, repoA, "init", "-b", "main")
	runGitTest(t, repoA, "add", ".")
	runGitTest(t, repoA, "commit", "-m", "init a")

	writeTestFile(t, filepath.Join(repoB, "go.mod"), "module example.com/b\n\ngo 1.24\n")
	runGitTest(t, repoB, "init", "-b", "main")
	runGitTest(t, repoB, "add", ".")
	runGitTest(t, repoB, "commit", "-m", "init b")

	// 1. Intra-repo cd -> silent "{}\n" (0 prompt tokens!), while still writing CLAUDE_ENV_FILE if enabled.
	envFile := filepath.Join(parent, "cwd-changed.env")
	t.Setenv("GIT_PAGER", "")
	opts := DefaultOptions()
	opts.ExportEnv = true
	opts.ClaudeEnvFile = envFile
	sameRepoPayload := fmt.Sprintf(`{"old_cwd":%q,"cwd":%q,"hook_event_name":"CwdChanged"}`, repoA, subA)
	gotSame := RunHook(context.Background(), strings.NewReader(sameRepoPayload), AgentClaude, "", opts)
	if gotSame != "{}\n" {
		t.Fatalf("intra-repo CwdChanged should emit empty '{}', got: %s", gotSame)
	}
	if raw, err := os.ReadFile(envFile); err != nil || !strings.Contains(string(raw), "GIT_PAGER='cat'") {
		t.Fatalf("CwdChanged --export-env should still populate CLAUDE_ENV_FILE: err=%v raw=%q", err, string(raw))
	}

	// 2. Cross-repo cd -> compact <= 500 B snapshot with "(cwd changed)" header.
	crossPayload := fmt.Sprintf(`{"old_cwd":%q,"cwd":%q,"hook_event_name":"CwdChanged"}`, repoA, repoB)
	gotCross := RunHook(context.Background(), strings.NewReader(crossPayload), AgentClaude, "", DefaultOptions())
	var resp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(gotCross), &resp); err != nil {
		t.Fatalf("invalid CwdChanged JSON: %v\n%s", err, gotCross)
	}
	if resp.HookSpecificOutput.HookEventName != "CwdChanged" {
		t.Fatalf("expected hookEventName=CwdChanged, got %q", resp.HookSpecificOutput.HookEventName)
	}
	ctxText := resp.HookSpecificOutput.AdditionalContext
	if !strings.HasPrefix(ctxText, "[Workspace Snapshot (cwd changed)] repo-b") || len(ctxText) > DefaultCompactMaxBytes {
		t.Fatalf("unexpected cross-repo CwdChanged snapshot (%d B):\n%s", len(ctxText), ctxText)
	}
}

func TestNodeGoWorkspacesSubmodulesLFSStatusTimeoutAndHostDocs(t *testing.T) {
	// 1. Node workspace packages (pnpm-workspace.yaml + package.json object workspaces) and go.work uses.
	pnpmDir := t.TempDir()
	writeTestFile(t, filepath.Join(pnpmDir, "pnpm-workspace.yaml"), "packages:\n  - 'apps/*'\n  - packages/* # comment\n  - '!packages/ignored'\n  - libs/core\n")
	writeTestFile(t, filepath.Join(pnpmDir, "package.json"), `{"scripts":{"test":"vitest"}}`)
	if got := probeNodeMeta([]string{pnpmDir}); got != "node: pnpm (workspace: apps/*, packages/*, libs/core) | scripts: test" {
		t.Fatalf("pnpm workspace meta = %q", got)
	}

	yarnDir := t.TempDir()
	writeTestFile(t, filepath.Join(yarnDir, "yarn.lock"), "")
	writeTestFile(t, filepath.Join(yarnDir, "package.json"), `{"workspaces":{"packages":["a/*","b/*","c/*","d/*","e/*"]}}`)
	if got := probeNodeMeta([]string{yarnDir}); got != "node: yarn (workspace: a/*, b/*, c/*, d/*, +1)" {
		t.Fatalf("yarn object workspace meta = %q", got)
	}

	goWorkDir := t.TempDir()
	writeTestFile(t, filepath.Join(goWorkDir, "go.work"), "go 1.24\n\nuse (\n\t./api // core api\n\t./worker\n\t./pkg/shared\n)\n")
	if got := probeToolsMeta([]string{goWorkDir}); got != "tools: go.work (api, worker, pkg/shared)" {
		t.Fatalf("go.work tools meta = %q", got)
	}

	// 2. Uninitialized submodules + Git LFS detection (pure Go, 0 spawns) + traversal guard.
	subRepo := t.TempDir()
	writeTestFile(t, filepath.Join(subRepo, ".gitmodules"), `
[submodule "init-sub"]
	path = third_party/init-sub
	url = https://example.com/a.git
[submodule "missing-a"]
	path = third_party/missing-a
	url = https://example.com/b.git
[submodule "missing-b"]
	path = vendor/missing-b
	url = https://example.com/c.git
[submodule "escape"]
	path = ../outside
	url = https://example.com/evil.git
`)
	writeTestFile(t, filepath.Join(subRepo, "third_party", "init-sub", ".git"), "gitdir: ../../.git/modules/init-sub\n")
	writeTestFile(t, filepath.Join(subRepo, ".gitattributes"), "# filter=lfs comment\n*.bin filter=lfs diff=lfs merge=lfs -text\n")
	runGitTest(t, subRepo, "init", "-b", "main")
	runGitTest(t, subRepo, "add", ".gitattributes")
	runGitTest(t, subRepo, "commit", "-m", "init")

	subOut := Build(context.Background(), subRepo, DefaultOptions())
	if !strings.Contains(subOut, "2 uninit submodules, lfs)") {
		t.Fatalf("expected '2 uninit submodules, lfs' in git header:\n%s", subOut)
	}

	// 3. Status timeout surfaces explicitly in git header when git status hits deadline.
	timeoutFormatted := formatHeaderGit(subRepo, gitProbeResult{
		meta:           &gitMeta{headBranch: "main"},
		headSHA:        "abc1234",
		statusTimedOut: true,
	}, DefaultOptions(), 520)
	if !strings.Contains(timeoutFormatted, "git: main @abc1234 (status timeout)") {
		t.Fatalf("expected explicit status timeout indicator, got:\n%s", timeoutFormatted)
	}

	// 4. Host-native docs deduplication across Cursor, Qwen, Gemini fallback, and OpenCode fallback.
	docsRepo := t.TempDir()
	writeTestFile(t, filepath.Join(docsRepo, "README.md"), "# R\n")
	writeTestFile(t, filepath.Join(docsRepo, "AGENTS.md"), "# A\n")
	writeTestFile(t, filepath.Join(docsRepo, "CLAUDE.md"), "# C\n")
	writeTestFile(t, filepath.Join(docsRepo, "QWEN.md"), "# Q\n")
	writeTestFile(t, filepath.Join(docsRepo, "src", "main.go"), "package main\n")

	for _, ag := range []AgentFormat{AgentCursor, AgentQwen, AgentGemini} {
		m := probeProjectMeta(docsRepo, "", ag)
		if strings.Contains(m.docsLine, "AGENTS.md") {
			t.Errorf("%s should hide natively loaded/fallback AGENTS.md: %q", ag, m.docsLine)
		}
	}
	// When GEMINI.md IS present, Gemini CLI loads GEMINI.md (not AGENTS.md), so AGENTS.md stays visible.
	writeTestFile(t, filepath.Join(docsRepo, "GEMINI.md"), "# G\n")
	gemWithBoth := probeProjectMeta(docsRepo, "", AgentGemini)
	if strings.Contains(gemWithBoth.docsLine, "GEMINI.md") || !strings.Contains(gemWithBoth.docsLine, "AGENTS.md") {
		t.Errorf("gemini with GEMINI.md should hide GEMINI.md and keep AGENTS.md: %q", gemWithBoth.docsLine)
	}

	// Qwen Code also omits QWEN.md from tree:.
	qwenOpts := DefaultOptions()
	qwenOpts.Agent = AgentQwen
	qwenOpts.GitTimeout = time.Second
	qwenSnap := Build(context.Background(), docsRepo, qwenOpts)
	if strings.Contains(qwenSnap, "QWEN.md") {
		t.Errorf("qwen snapshot should omit natively preloaded QWEN.md:\n%s", qwenSnap)
	}

	// OpenCode hides CLAUDE.md when AGENTS.md is absent (native fallback).
	ocFallbackDir := t.TempDir()
	writeTestFile(t, filepath.Join(ocFallbackDir, "README.md"), "# R\n")
	writeTestFile(t, filepath.Join(ocFallbackDir, "CLAUDE.md"), "# C\n")
	ocMeta := probeProjectMeta(ocFallbackDir, "", AgentOpenCode)
	if strings.Contains(ocMeta.docsLine, "CLAUDE.md") {
		t.Errorf("opencode without AGENTS.md should hide fallback CLAUDE.md: %q", ocMeta.docsLine)
	}
}
