package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dankosik/agent-fast/internal/snapshot"
)

func TestWritePluginBundle(t *testing.T) {
	dir := t.TempDir()
	if err := writePluginBundle(dir, "/usr/local/bin/agent-fast", []string{"batch_search", "apply_edits"}); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"plugin.json", "mcp_config.json", "hooks.json", filepath.Join("rules", "AGENTS.md")} {
		p := filepath.Join(dir, rel)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing generated file %s: %v", rel, err)
		}
		if strings.HasSuffix(rel, ".json") {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatalf("invalid JSON in %s: %v", rel, err)
			}
		}
	}

	mcpRaw, _ := os.ReadFile(filepath.Join(dir, "mcp_config.json"))
	if !strings.Contains(string(mcpRaw), `"eager": true`) {
		t.Fatalf("expected eager tools in mcp_config.json:\n%s", string(mcpRaw))
	}

	hooksRaw, _ := os.ReadFile(filepath.Join(dir, "hooks.json"))
	var hooksDoc map[string]struct {
		Enabled      bool `json:"enabled"`
		SessionStart []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"SessionStart"`
	}
	if err := json.Unmarshal(hooksRaw, &hooksDoc); err != nil {
		t.Fatalf("failed to parse hooks.json: %v", err)
	}
	spec, ok := hooksDoc["agent-fast-snapshot"]
	if !ok {
		t.Fatalf("expected agent-fast-snapshot key in hooks.json:\n%s", string(hooksRaw))
	}
	if !spec.Enabled {
		t.Fatalf("expected enabled: true on agent-fast-snapshot in hooks.json:\n%s", string(hooksRaw))
	}
	if len(spec.SessionStart) != 1 || !strings.Contains(spec.SessionStart[0].Command, "snapshot --agent agy") || spec.SessionStart[0].Timeout != 3 {
		t.Fatalf("unexpected SessionStart handler in hooks.json:\n%s", string(hooksRaw))
	}

	rulesRaw, _ := os.ReadFile(filepath.Join(dir, "rules", "AGENTS.md"))
	rules := string(rulesRaw)
	for _, want := range []string{
		"codegraph: ready",
		"codegraph_explore",
		"read_file",
		">=2 searches",
		">10 KB spill",
		"stat-first",
		"batch_search",
		">=2 `edit_file`",
		">=2 `write_file`",
		"edit + verify",
		"2.0-2.7s/call",
		"apply_edits",
		"rtk",
		"base SHA",
		"worktree path",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("expected rules/AGENTS.md to contain %q, got:\n%s", want, rules)
		}
	}
}

func TestWritePluginBundleToolSubset(t *testing.T) {
	dir := t.TempDir()
	if err := writePluginBundle(dir, "/usr/local/bin/agent-fast", []string{"batch_search"}); err != nil {
		t.Fatal(err)
	}
	rulesRaw, err := os.ReadFile(filepath.Join(dir, "rules", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	rules := string(rulesRaw)
	if strings.Contains(rules, "apply_edits") {
		t.Fatalf("did not expect apply_edits in batch_search-only rules:\n%s", rules)
	}
	if !strings.Contains(rules, "4. **Delegate cleanly to subagents**") {
		t.Fatalf("expected sequential guideline numbering when one tool is omitted:\n%s", rules)
	}
}

func TestCmdHookConfigAllAgents(t *testing.T) {
	const binPath = "/opt/my tools/agent-fast"

	t.Run("agy", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "agy", "--bin", binPath}, &out, &errBuf); code != 0 {
			t.Fatalf("unexpected exit %d, stderr=%s", code, errBuf.String())
		}
		var doc map[string]struct {
			Enabled      bool `json:"enabled"`
			SessionStart []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"SessionStart"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("invalid agy JSON: %v\n%s", err, out.String())
		}
		spec := doc["agent-fast-snapshot"]
		if !spec.Enabled || len(spec.SessionStart) != 1 {
			t.Fatalf("unexpected agy hook spec: %+v", spec)
		}
		wantCmd := fmt.Sprintf("%q snapshot --agent agy", binPath)
		if spec.SessionStart[0].Command != wantCmd || spec.SessionStart[0].Timeout != 3 {
			t.Fatalf("unexpected agy command/timeout: %+v", spec.SessionStart[0])
		}
	})

	t.Run("claude", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "claude", "--bin", binPath}, &out, &errBuf); code != 0 {
			t.Fatalf("unexpected exit %d, stderr=%s", code, errBuf.String())
		}
		var doc struct {
			Hooks map[string][]struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("invalid claude JSON: %v\n%s", err, out.String())
		}
		sess := doc.Hooks["SessionStart"]
		sub := doc.Hooks["SubagentStart"]
		if len(sess) != 1 || len(sess[0].Hooks) != 1 {
			t.Fatalf("expected SessionStart hook in claude config: %s", out.String())
		}
		if len(sub) != 1 || len(sub[0].Hooks) != 1 {
			t.Fatalf("expected SubagentStart hook in claude config: %s", out.String())
		}
		if sess[0].Hooks[0].Command != fmt.Sprintf("%q snapshot --agent claude", binPath) || sess[0].Hooks[0].Timeout != 3 {
			t.Fatalf("unexpected claude SessionStart hook: %+v", sess[0].Hooks[0])
		}
		if sub[0].Hooks[0].Command != fmt.Sprintf("%q snapshot --agent claude --compact", binPath) || sub[0].Hooks[0].Timeout != 3 {
			t.Fatalf("unexpected claude SubagentStart hook: %+v", sub[0].Hooks[0])
		}
	})

	t.Run("codex", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "codex", "--bin", binPath}, &out, &errBuf); code != 0 {
			t.Fatalf("unexpected exit %d, stderr=%s", code, errBuf.String())
		}
		if strings.Contains(out.String(), "SubagentStart") || strings.Contains(out.String(), "--compact") {
			t.Fatalf("codex hook-config must emit SessionStart ONLY (no SubagentStart/--compact):\n%s", out.String())
		}
		var doc struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("invalid codex JSON: %v\n%s", err, out.String())
		}
		sess := doc.Hooks["SessionStart"]
		if len(sess) != 1 || len(sess[0].Hooks) != 1 {
			t.Fatalf("expected SessionStart in codex config: %s", out.String())
		}
		if sess[0].Hooks[0].Command != fmt.Sprintf("%q snapshot --agent codex", binPath) || sess[0].Hooks[0].Timeout != 3 {
			t.Fatalf("unexpected codex SessionStart hook: %+v", sess[0].Hooks[0])
		}
	})

	t.Run("cursor", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "cursor", "--bin", binPath}, &out, &errBuf); code != 0 {
			t.Fatalf("unexpected exit %d, stderr=%s", code, errBuf.String())
		}
		var doc struct {
			Version int `json:"version"`
			Hooks   map[string][]struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("invalid cursor JSON: %v\n%s", err, out.String())
		}
		if doc.Version != 1 {
			t.Fatalf("expected cursor version 1, got %d", doc.Version)
		}
		if len(doc.Hooks["sessionStart"]) != 1 || doc.Hooks["sessionStart"][0].Command != fmt.Sprintf("%q snapshot --agent cursor", binPath) {
			t.Fatalf("unexpected cursor sessionStart: %+v", doc.Hooks["sessionStart"])
		}
		if len(doc.Hooks["subagentStart"]) != 1 || doc.Hooks["subagentStart"][0].Command != fmt.Sprintf("%q snapshot --agent cursor --compact", binPath) {
			t.Fatalf("unexpected cursor subagentStart: %+v", doc.Hooks["subagentStart"])
		}
	})

	t.Run("qwen", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "qwen", "--bin", binPath}, &out, &errBuf); code != 0 {
			t.Fatalf("unexpected exit %d, stderr=%s", code, errBuf.String())
		}
		var doc struct {
			Hooks map[string][]struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("invalid qwen JSON: %v\n%s", err, out.String())
		}
		sess := doc.Hooks["SessionStart"]
		sub := doc.Hooks["SubagentStart"]
		if len(sess) != 1 || len(sess[0].Hooks) != 1 || len(sub) != 1 || len(sub[0].Hooks) != 1 {
			t.Fatalf("expected SessionStart and SubagentStart in qwen config:\n%s", out.String())
		}
		if sess[0].Hooks[0].Command != fmt.Sprintf("%q snapshot --agent qwen", binPath) || sess[0].Hooks[0].Timeout != 5000 {
			t.Fatalf("unexpected qwen SessionStart hook (timeout must be 5000 ms): %+v", sess[0].Hooks[0])
		}
		if sub[0].Hooks[0].Command != fmt.Sprintf("%q snapshot --agent qwen --compact", binPath) || sub[0].Hooks[0].Timeout != 5000 {
			t.Fatalf("unexpected qwen SubagentStart hook (timeout must be 5000 ms): %+v", sub[0].Hooks[0])
		}
	})

	t.Run("opencode", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "opencode", "--bin", binPath}, &out, &errBuf); code != 0 {
			t.Fatalf("unexpected exit %d, stderr=%s", code, errBuf.String())
		}
		js := out.String()
		for _, want := range []string{
			`import { execFileSync } from "node:child_process";`,
			`const BIN = "/opt/my tools/agent-fast";`,
			`const TIMEOUT_MS = 1000;`,
			`["snapshot", "--agent", "opencode", "--cwd", cwd]`,
			`snapshotCache`,
			`typeof system[0] === "object" && system[0] !== null`,
			`async setup(ctx)`,
			`ctx.session.hook("context", async (event, output)`,
			`Array.isArray(output?.system)`,
			`async server(input)`,
			`"experimental.chat.system.transform"`,
			`export default AgentFastSnapshotPlugin;`,
		} {
			if !strings.Contains(js, want) {
				t.Errorf("expected opencode plugin to contain %q, got:\n%s", want, js)
			}
		}
	})

	t.Run("subagent-flag", func(t *testing.T) {
		for _, tc := range []struct {
			agent   string
			wantKey string
			omitKey string
		}{
			{"claude", "SubagentStart", "SessionStart"},
			{"cursor", "subagentStart", "sessionStart"},
			{"qwen", "SubagentStart", "SessionStart"},
		} {
			var out, errBuf bytes.Buffer
			if code := runHookConfig([]string{"--agent", tc.agent, "--bin", binPath, "--subagent"}, &out, &errBuf); code != 0 {
				t.Fatalf("%s --subagent exit %d, stderr=%s", tc.agent, code, errBuf.String())
			}
			s := out.String()
			if !strings.Contains(s, tc.wantKey) || !strings.Contains(s, "--compact") {
				t.Fatalf("%s --subagent expected %s with --compact:\n%s", tc.agent, tc.wantKey, s)
			}
			if strings.Contains(s, tc.omitKey) {
				t.Fatalf("%s --subagent should omit %s:\n%s", tc.agent, tc.omitKey, s)
			}
		}

		for _, unsupported := range []string{"codex", "agy", "opencode"} {
			var out, errBuf bytes.Buffer
			if code := runHookConfig([]string{"--agent", unsupported, "--bin", binPath, "--subagent"}, &out, &errBuf); code != 2 {
				t.Fatalf("%s --subagent expected exit 2, got %d (out=%q err=%q)", unsupported, code, out.String(), errBuf.String())
			}
			if out.Len() != 0 {
				t.Fatalf("%s --subagent expected empty stdout on error, got %q", unsupported, out.String())
			}
		}
	})

	t.Run("invalid-agent", func(t *testing.T) {
		for _, bad := range []string{"plain", "auto", "nope"} {
			var out, errBuf bytes.Buffer
			if code := runHookConfig([]string{"--agent", bad}, &out, &errBuf); code != 2 {
				t.Fatalf("--agent %s expected exit 2, got %d", bad, code)
			}
		}
	})
}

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
	if !strings.HasPrefix(ocOut.String(), "[Workspace Snapshot]") {
		t.Fatalf("expected opencode plain snapshot text, got:\n%s", ocOut.String())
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
