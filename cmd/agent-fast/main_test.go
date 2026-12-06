package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dankosik/agent-fast/internal/snapshot"
)

func TestCmdSnapshotCompactAndAgents(t *testing.T) {
	dir := t.TempDir()
	// Populate enough structure so a full snapshot exceeds DefaultCompactMaxBytes (500 B).
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("go.mod", "module example.com/demo-compact-test\n\ngo 1.24\n")
	mustWrite("package.json", `{"name":"demo","scripts":{"build":"vite build","check":"tsc --noEmit","dev":"vite","lint":"eslint .","test":"vitest run","typecheck":"tsc -b"}}`)
	mustWrite("pnpm-lock.yaml", "lockfileVersion: '9.0'\n")
	mustWrite("Makefile", "build:\n\tgo build ./...\ntest:\n\tgo test ./...\nlint:\n\tgo vet ./...\ncheck: lint test\n")
	mustWrite("README.md", "# demo\n")
	mustWrite("AGENTS.md", "# rules\n")
	mustWrite("mise.toml", "[tools]\ngo = \"1.24\"\n")
	mustWrite("justfile", "default:\n\techo ok\n")
	for _, sub := range []string{
		"cmd/server/main.go",
		"cmd/cli/main.go",
		"internal/auth/handler.go",
		"internal/auth/token.go",
		"internal/storage/postgres.go",
		"internal/storage/cache.go",
		"internal/worker/queue.go",
		"internal/metrics/prom.go",
		"pkg/client/http.go",
		"pkg/schema/types.go",
		"services/gateway/main.go",
		"services/billing/main.go",
		"migrations/001_init.sql",
		"tests/integration_test.go",
		"web/src/app.tsx",
		"web/src/router.tsx",
		"scripts/release.sh",
		"scripts/deploy.sh",
		"docs/architecture.md",
		"docs/deployment.md",
		"plans/roadmap.md",
		"specs/api.md",
		".github/workflows/ci.yml",
	} {
		mustWrite(sub, "// sample\n")
	}

	var fullOut, errBuf bytes.Buffer
	if code := runSnapshot([]string{"--agent", "plain", "--cwd", dir}, nil, &fullOut, &errBuf); code != 0 {
		t.Fatalf("full snapshot exit %d", code)
	}
	fullText := strings.TrimSpace(fullOut.String())
	if len(fullText) <= snapshot.DefaultCompactMaxBytes {
		t.Fatalf("test fixture expected full snapshot > %d bytes, got %d:\n%s", snapshot.DefaultCompactMaxBytes, len(fullText), fullText)
	}

	// Compact mode without explicit --max-bytes should automatically apply DefaultCompactMaxBytes (500 B).
	var compactOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "plain", "--cwd", dir, "--compact"}, nil, &compactOut, &errBuf); code != 0 {
		t.Fatalf("compact snapshot exit %d", code)
	}
	compactText := strings.TrimSpace(compactOut.String())
	if compactText == "" {
		t.Fatal("expected non-empty compact snapshot")
	}
	if len(compactText) > snapshot.DefaultCompactMaxBytes {
		t.Fatalf("compact snapshot exceeded %d bytes (%d B):\n%s", snapshot.DefaultCompactMaxBytes, len(compactText), compactText)
	}
	if len(compactText) >= len(fullText) {
		t.Fatalf("expected compact (%d B) < full (%d B)", len(compactText), len(fullText))
	}

	// Explicit --max-bytes alongside --compact should override DefaultCompactMaxBytes.
	var customOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "plain", "--cwd", dir, "--compact", "--max-bytes", "320"}, nil, &customOut, &errBuf); code != 0 {
		t.Fatalf("custom compact snapshot exit %d", code)
	}
	customText := strings.TrimSpace(customOut.String())
	if customText == "" || len(customText) > 320 {
		t.Fatalf("expected custom compact snapshot <= 320 B, got %d B:\n%s", len(customText), customText)
	}

	// Claude and Qwen SubagentStart with --compact should echo SubagentStart and cap additionalContext <= 500 B.
	for _, agent := range []string{"claude", "qwen"} {
		payload, _ := json.Marshal(map[string]string{
			"cwd":             dir,
			"hook_event_name": "SubagentStart",
		})
		var hookOut bytes.Buffer
		if code := runSnapshot([]string{"--agent", agent, "--compact"}, bytes.NewReader(payload), &hookOut, &errBuf); code != 0 {
			t.Fatalf("%s compact SubagentStart exit %d", agent, code)
		}
		var parsed struct {
			HookSpecificOutput struct {
				HookEventName     string `json:"hookEventName"`
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(hookOut.Bytes(), &parsed); err != nil {
			t.Fatalf("%s compact output invalid JSON: %v\n%s", agent, err, hookOut.String())
		}
		if parsed.HookSpecificOutput.HookEventName != "SubagentStart" {
			t.Fatalf("%s expected hookEventName=SubagentStart, got %q", agent, parsed.HookSpecificOutput.HookEventName)
		}
		ctxLen := len(parsed.HookSpecificOutput.AdditionalContext)
		if ctxLen == 0 || ctxLen > snapshot.DefaultCompactMaxBytes {
			t.Fatalf("%s compact additionalContext len=%d (expected 1..%d)", agent, ctxLen, snapshot.DefaultCompactMaxBytes)
		}
	}

	// OpenCode emits plain text directly for the ESM plugin shim.
	var ocOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "opencode", "--cwd", dir}, nil, &ocOut, &errBuf); code != 0 {
		t.Fatalf("opencode snapshot exit %d", code)
	}
	if !strings.HasPrefix(ocOut.String(), "[Workspace Snapshot (at session start)]") {
		t.Fatalf("expected opencode plain snapshot text, got:\n%s", ocOut.String())
	}

	// Plain mode with an empty non-nil stdin pipe and no --cwd must fall back to cwd (not 0 bytes).
	var pipedPlain bytes.Buffer
	if code := runSnapshot([]string{"--agent", "plain"}, bytes.NewReader(nil), &pipedPlain, &errBuf); code != 0 {
		t.Fatalf("piped plain snapshot exit %d", code)
	}
	if !strings.HasPrefix(pipedPlain.String(), "[Workspace Snapshot (at session start)]") {
		t.Fatalf("expected non-empty snapshot for plain mode with empty piped stdin, got %q", pipedPlain.String())
	}

	// --no-tree omits tree: section and --post-compact switches header + 1-level tree.
	var noTreeOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "plain", "--cwd", dir, "--no-tree"}, nil, &noTreeOut, &errBuf); code != 0 {
		t.Fatalf("no-tree snapshot exit %d", code)
	}
	if strings.Contains(noTreeOut.String(), "\ntree:") {
		t.Fatalf("--no-tree must omit tree: section:\n%s", noTreeOut.String())
	}
	var pcOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "plain", "--cwd", dir, "--post-compact"}, nil, &pcOut, &errBuf); code != 0 {
		t.Fatalf("post-compact snapshot exit %d", code)
	}
	if !strings.HasPrefix(pcOut.String(), "[Workspace Snapshot (after compaction)]") {
		t.Fatalf("expected post-compaction header, got:\n%s", pcOut.String())
	}

	// Claude payload omitting cwd still resolves via CLAUDE_PROJECT_DIR and writes CLAUDE_ENV_FILE when --export-env is set.
	envFile := filepath.Join(dir, "claude.env")
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	t.Setenv("CLAUDE_ENV_FILE", envFile)
	t.Setenv("GIT_PAGER", "")
	var envSnapOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "claude", "--export-env"}, strings.NewReader(`{"session_id":"s1","hook_event_name":"SessionStart","source":"compact"}`), &envSnapOut, &errBuf); code != 0 {
		t.Fatalf("claude --export-env exit %d", code)
	}
	if !strings.Contains(envSnapOut.String(), "[Workspace Snapshot (after compaction)]") {
		t.Fatalf("expected missing-cwd Claude payload to resolve via CLAUDE_PROJECT_DIR, got:\n%s", envSnapOut.String())
	}
	if envRaw, err := os.ReadFile(envFile); err != nil || !strings.Contains(string(envRaw), "GIT_PAGER='cat'") {
		t.Fatalf("expected --export-env to populate CLAUDE_ENV_FILE: err=%v raw=%q", err, string(envRaw))
	}

	// Antigravity SessionStart payload emits injectSteps JSON, suppresses AGENTS.md/GEMINI.md,
	// and never emits dotdirs:.
	mustWrite("GEMINI.md", "# gemini\n")
	mustWrite(".agents/skills/demo/SKILL.md", "# skill\n")
	mustWrite(".claude/settings.json", "{}\n")
	mustWrite(".codex/config.toml", "")
	agyPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-1",
		"workspacePaths": []string{dir},
	})
	var agyOut bytes.Buffer
	if code := runSnapshot([]string{"--agent", "agy"}, bytes.NewReader(agyPayload), &agyOut, &errBuf); code != 0 {
		t.Fatalf("agy snapshot exit %d", code)
	}
	var agyParsed struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(agyOut.Bytes(), &agyParsed); err != nil {
		t.Fatalf("agy snapshot invalid JSON: %v\n%s", err, agyOut.String())
	}
	if len(agyParsed.InjectSteps) != 1 {
		t.Fatalf("expected 1 agy injectStep, got %d:\n%s", len(agyParsed.InjectSteps), agyOut.String())
	}
	agyText := agyParsed.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.HasPrefix(agyText, "[Workspace Snapshot (at session start)]") {
		t.Fatalf("unexpected agy snapshot header:\n%s", agyText)
	}
	for _, forbid := range []string{"AGENTS.md", "GEMINI.md", "dotdirs:"} {
		if strings.Contains(agyText, forbid) {
			t.Errorf("agy snapshot should omit %q:\n%s", forbid, agyText)
		}
	}

	// Fail open on invalid flags or unknown agent.
	for _, badArgs := range [][]string{{"--unknown-flag"}, {"--agent", "nonexistent"}} {
		var badOut bytes.Buffer
		if code := runSnapshot(badArgs, nil, &badOut, &errBuf); code != 0 {
			t.Fatalf("args %v should fail open with exit 0, got %d", badArgs, code)
		}
		if badOut.String() != "{}\n" {
			t.Fatalf("args %v expected {}\n, got %q", badArgs, badOut.String())
		}
	}
}
