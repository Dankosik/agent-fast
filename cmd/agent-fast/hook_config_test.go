package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
		if sess[0].Matcher != "startup|clear|compact" {
			t.Fatalf("expected claude SessionStart matcher='startup|clear|compact', got %q", sess[0].Matcher)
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
				Matcher string `json:"matcher"`
				Hooks   []struct {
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
		if sess[0].Matcher != "startup|clear|compact" {
			t.Fatalf("expected codex SessionStart matcher='startup|clear|compact', got %q", sess[0].Matcher)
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
		if len(doc.Hooks["subagentStart"]) != 0 {
			t.Fatalf("cursor hook-config must omit subagentStart (permission gate): %+v", doc.Hooks["subagentStart"])
		}
	})

	t.Run("gemini", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "gemini", "--bin", binPath}, &out, &errBuf); code != 0 {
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
			t.Fatalf("invalid gemini JSON: %v\n%s", err, out.String())
		}
		sess := doc.Hooks["SessionStart"]
		if len(sess) != 1 || len(sess[0].Hooks) != 1 {
			t.Fatalf("expected SessionStart in gemini config:\n%s", out.String())
		}
		if sess[0].Matcher != "startup|clear" {
			t.Fatalf("expected gemini SessionStart matcher='startup|clear', got %q", sess[0].Matcher)
		}
		if sess[0].Hooks[0].Command != fmt.Sprintf("%q snapshot --agent gemini", binPath) || sess[0].Hooks[0].Timeout != 5000 {
			t.Fatalf("unexpected gemini SessionStart hook: %+v", sess[0].Hooks[0])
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
		if sess[0].Matcher != "startup|clear|compact" {
			t.Fatalf("expected qwen SessionStart matcher='startup|clear|compact', got %q", sess[0].Matcher)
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
			`agent-fast-snapshot.js`,
			`import { execFile } from "node:child_process";`,
			`const BIN = "/opt/my tools/agent-fast";`,
			`const TIMEOUT_MS = 2500;`,
			`const MAX_CACHE_ENTRIES = 512;`,
			`["snapshot", "--agent", "opencode", "--cwd", cwd]`,
			`snapshotCache`,
			`typeof system[0] === "string"`,
			`system.push({ type: "text", text });`,
			`async setup(ctx)`,
			`ctx.session.hook("context", async (event, output)`,
			`ctx.session.hook("compaction"`,
			`Array.isArray(output?.system)`,
			`async server(input)`,
			`"experimental.chat.system.transform"`,
			`"experimental.session.compacting"`,
			`export default AgentFastSnapshotPlugin;`,
		} {
			if !strings.Contains(js, want) {
				t.Errorf("expected opencode plugin to contain %q, got:\n%s", want, js)
			}
		}
		if strings.Contains(js, "execFileSync") || strings.Contains(js, ".mjs") {
			t.Errorf("opencode plugin must use async execFile and .js filename, got:\n%s", js)
		}
	})

	t.Run("subagent-flag", func(t *testing.T) {
		for _, tc := range []struct {
			agent   string
			wantKey string
			omitKey string
		}{
			{"claude", "SubagentStart", "SessionStart"},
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

		for _, unsupported := range []string{"codex", "cursor", "agy", "gemini", "opencode"} {
			var out, errBuf bytes.Buffer
			if code := runHookConfig([]string{"--agent", unsupported, "--bin", binPath, "--subagent"}, &out, &errBuf); code != 2 {
				t.Fatalf("%s --subagent expected exit 2, got %d (out=%q err=%q)", unsupported, code, out.String(), errBuf.String())
			}
			if out.Len() != 0 {
				t.Fatalf("%s --subagent expected empty stdout on error, got %q", unsupported, out.String())
			}
		}
	})

	t.Run("export-env-and-cwd-changed", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runHookConfig([]string{"--agent", "claude", "--bin", binPath, "--export-env", "--cwd-changed"}, &out, &errBuf); code != 0 {
			t.Fatalf("claude --export-env --cwd-changed exit %d, stderr=%s", code, errBuf.String())
		}
		s := out.String()
		for _, want := range []string{`"CwdChanged"`, `snapshot --agent claude --export-env`} {
			if !strings.Contains(s, want) {
				t.Errorf("claude config missing %q:\n%s", want, s)
			}
		}

		out.Reset()
		errBuf.Reset()
		if code := runHookConfig([]string{"--agent", "cursor", "--bin", binPath, "--export-env"}, &out, &errBuf); code != 0 {
			t.Fatalf("cursor --export-env exit %d, stderr=%s", code, errBuf.String())
		}
		if !strings.Contains(out.String(), `snapshot --agent cursor --export-env`) {
			t.Errorf("cursor --export-env missing flag:\n%s", out.String())
		}

		out.Reset()
		errBuf.Reset()
		if code := runHookConfig([]string{"--agent", "codex", "--bin", binPath, "--cwd-changed"}, &out, &errBuf); code != 2 {
			t.Fatalf("codex --cwd-changed expected exit 2, got %d", code)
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

func TestOpenCodePluginRuntimeBehavior(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	dir := t.TempDir()
	// Fake agent-fast binary using pure POSIX shell arithmetic (0 extra subshells).
	counterFile := filepath.Join(dir, "count.txt")
	fakeBin := filepath.Join(dir, "fake-agent-fast.sh")
	script := fmt.Sprintf("#!/bin/sh\nn=0\nif [ -f %q ]; then read n < %q; fi\nn=$((n + 1))\nprintf '%%s\\n' \"$n\" > %q\nprintf '[Workspace Snapshot (at session start)] demo-run-%%s\\n' \"$n\"\n", counterFile, counterFile, counterFile)
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Render plugin as .js inside an ESM package dir.
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type":"module"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	pluginPath := filepath.Join(dir, "agent-fast-snapshot.js")
	if err := os.WriteFile(pluginPath, []byte(renderOpenCodePlugin(fakeBin)), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run real Node.js verification of v2 empty system[], LRU cache stability, session.get error immunity, and compaction invalidation.
	runner := filepath.Join(dir, "verify.mjs")
	runnerJS := fmt.Sprintf(`
import assert from "node:assert/strict";
import plugin from %q;

const hooks = {};
let sessionGetCalls = 0;
let failSessionGet = false;

await plugin.setup({
  directory: "/tmp/fallback",
  session: {
    async hook(name, fn) { hooks[name] = fn; },
    async get({ sessionID }) {
      sessionGetCalls++;
      if (failSessionGet) throw new Error("transient rpc error");
      return { data: { directory: "/tmp/proj-" + sessionID } };
    },
  },
});

assert.equal(typeof hooks.context, "function");
assert.equal(typeof hooks.compaction, "function");

// 1. Empty system[] in OpenCode v2.2.7 (single-arg event.system) MUST receive { type: "text", text } object.
const ev1 = { sessionID: "s1", system: [] };
await hooks.context(ev1);
assert.equal(ev1.system.length, 1);
assert.deepEqual(ev1.system[0], { type: "text", text: "[Workspace Snapshot (at session start)] demo-run-1" });
assert.equal(sessionGetCalls, 1);

// 2. Subsequent turns (including dual-arg output.system) MUST hit sessionID cache even if session.get fails.
failSessionGet = true;
const out2 = { system: [] };
await hooks.context({ sessionID: "s1" }, out2);
assert.deepEqual(out2.system[0], { type: "text", text: "[Workspace Snapshot (at session start)] demo-run-1" });
assert.equal(sessionGetCalls, 1, "turn 2 should hit cache before calling session.get");

// 3. Compaction invalidates only the compacted sessionID.
failSessionGet = false;
await hooks.compaction({ sessionID: "s1" });
const ev3 = { sessionID: "s1", system: [] };
await hooks.context(ev3);
assert.deepEqual(ev3.system[0], { type: "text", text: "[Workspace Snapshot (at session start)] demo-run-2" });
assert.equal(sessionGetCalls, 2);

// 4. Concurrent calls for the same sessionID deduplicate BEFORE session.get (1 RPC, 1 spawn).
const ev4a = { sessionID: "s-concurrent", system: [] };
const ev4b = { sessionID: "s-concurrent", system: [] };
await Promise.all([hooks.context(ev4a), hooks.context(ev4b)]);
assert.deepEqual(ev4a.system[0], ev4b.system[0]);
assert.equal(sessionGetCalls, 3, "concurrent context calls must share a single session.get + execFile");

// 5. Compaction while an initial snapshot is still in-flight must NOT poison the post-compaction cache.
let releaseSlowGet;
const slowHooks = {};
await plugin.setup({
  directory: "/tmp/fallback",
  session: {
    async hook(name, fn) { slowHooks[name] = fn; },
    async get() {
      await new Promise((r) => { releaseSlowGet = r; });
      return { data: { location: { directory: "/tmp/slow-proj" } } };
    },
  },
});
const evSlow = { sessionID: "s-race", system: [] };
const slowPromise = slowHooks.context(evSlow);
await new Promise((r) => setTimeout(r, 15));
await slowHooks.compaction({ sessionID: "s-race" });
releaseSlowGet();
await slowPromise;
// Post-compaction turn must NOT reuse the pre-compaction in-flight result!
const evAfter = { sessionID: "s-race", system: [] };
const afterPromise = slowHooks.context(evAfter);
await new Promise((r) => setTimeout(r, 15));
releaseSlowGet();
await afterPromise;
assert.notEqual(evSlow.system[0].text, evAfter.system[0].text, "pre-compaction in-flight snapshot must not poison post-compaction cache");

	// 6. v1 server entrypoint pushes plain string and invalidates on experimental.session.compacting.
	const v1 = await plugin.server({ directory: "/tmp/v1proj" });
	const v1Out = { system: [] };
	await v1["experimental.chat.system.transform"]({ sessionID: "v1s" }, v1Out);
	assert.ok(typeof v1Out.system[0] === "string" && v1Out.system[0].startsWith("[Workspace Snapshot (at session start)] demo-run-"));
	const v1First = v1Out.system[0];
	const v1Comp = { context: [] };
	await v1["experimental.session.compacting"]({ sessionID: "v1s" }, v1Comp);
	assert.equal(v1Comp.context.length, 1, "compacting hook should push refreshed snapshot when output.context[] is present");
	const v1Out2 = { system: [] };
	await v1["experimental.chat.system.transform"]({ sessionID: "v1s" }, v1Out2);
	assert.notEqual(v1Out2.system[0], v1First);
	`, pluginPath)
	if err := os.WriteFile(runner, []byte(runnerJS), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodePath, runner)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node runtime verification of OpenCode plugin failed: %v\n%s", err, string(out))
	}

	// 7. Verify --export-env wires v2 ctx.shell.hook("create.before") and v1 "shell.env" cleanly.
	t.Setenv("GIT_PAGER", "")
	t.Setenv("PAGER", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("VIRTUAL_ENV", "")
	projWithVenv := filepath.Join(dir, "pyproj")
	venvBin := filepath.Join(projWithVenv, ".venv", "bin")
	if err := os.MkdirAll(venvBin, 0o755); err != nil {
		t.Fatal(err)
	}
	envPluginPath := filepath.Join(dir, "agent-fast-snapshot-env.js")
	if err := os.WriteFile(envPluginPath, []byte(renderOpenCodePluginWithOpts(fakeBin, true)), 0o644); err != nil {
		t.Fatal(err)
	}
	envRunner := filepath.Join(dir, "verify-env.mjs")
	envRunnerJS := fmt.Sprintf(`
import assert from "node:assert/strict";
import plugin from %q;

let shellBefore;
await plugin.setup({
  directory: %q,
  session: { async hook() {} },
  shell: {
    async hook(name, fn) { if (name === "create.before") shellBefore = fn; },
  },
});
assert.equal(typeof shellBefore, "function");
const v2Ev = { cwd: %q, env: { PATH: "/usr/bin" } };
await shellBefore(v2Ev);
assert.ok(v2Ev.env.PATH.startsWith(%q), "v2 create.before must prepend .venv/bin: " + v2Ev.env.PATH);
assert.equal(v2Ev.env.GIT_PAGER, "cat");
assert.equal(v2Ev.env.NO_COLOR, "1");

const v1 = await plugin.server({ directory: %q });
const v1EnvOut = { env: { PATH: "/usr/bin", PAGER: "less" } };
await v1["shell.env"]({ cwd: %q }, v1EnvOut);
assert.ok(v1EnvOut.env.PATH.startsWith(%q), "v1 shell.env must prepend .venv/bin");
assert.equal(v1EnvOut.env.PAGER, "less", "existing PAGER must not be overridden");
assert.equal(v1EnvOut.env.GIT_PAGER, "cat");
`, envPluginPath, projWithVenv, projWithVenv, venvBin, projWithVenv, projWithVenv, venvBin)
	if err := os.WriteFile(envRunner, []byte(envRunnerJS), 0o644); err != nil {
		t.Fatal(err)
	}
	envCmd := exec.Command(nodePath, envRunner)
	if out, err := envCmd.CombinedOutput(); err != nil {
		t.Fatalf("node runtime verification of OpenCode --export-env plugin failed: %v\n%s", err, string(out))
	}
}
