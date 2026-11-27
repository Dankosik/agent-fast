package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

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
