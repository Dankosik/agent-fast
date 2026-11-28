package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunDoctorHealthyAndWarnings(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/doc\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(home, "agent-fast")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Clean healthy configuration across Claude (+ PostCompact/CwdChanged) + Codex + OpenCode -> exit 0, 0 warnings.
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{"matcher": "startup|clear|compact", "hooks": [{"type": "command", "command": %q}]}],
    "SubagentStart": [{"matcher": "", "hooks": [{"type": "command", "command": %q}]}],
    "PostCompact": [{"matcher": "", "hooks": [{"type": "command", "command": %q}]}],
    "CwdChanged": [{"matcher": "", "hooks": [{"type": "command", "command": %q}]}]
  }
}`, fmt.Sprintf("%q snapshot --agent claude", fakeBin), fmt.Sprintf("%q snapshot --agent claude --compact", fakeBin), fmt.Sprintf("%q snapshot --agent claude", fakeBin), fmt.Sprintf("%q snapshot --agent claude", fakeBin)))
	writeFile(t, filepath.Join(home, ".codex", "hooks.json"), fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{"matcher": "startup|clear|compact", "hooks": [{"type": "command", "command": %q}]}]
  }
}`, fmt.Sprintf("%q snapshot --agent codex", fakeBin)))
	writeFile(t, filepath.Join(home, ".config", "opencode", "plugins", "agent-fast-snapshot.js"), renderOpenCodePlugin(fakeBin))

	var out, errBuf bytes.Buffer
	code := runDoctor([]string{"--cwd", repo}, home, &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected healthy doctor exit 0, got %d:\n%s\nerr=%s", code, out.String(), errBuf.String())
	}
	for _, want := range []string{"determinism: ok", "post-compact:", "Claude Code  : ok", "Codex CLI    : ok", "OpenCode     : ok", "Summary: OK (3 configured agent(s), 0 warnings)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, out.String())
		}
	}

	// 2. Inject real failure modes:
	//    - Duplicate Claude SessionStart (project + user) with empty matcher firing on resume
	//    - Codex SubagentStart (cache bust)
	//    - Cursor subagentStart (permission gate mismatch)
	//    - Disabled Antigravity hook + missing binary
	writeFile(t, filepath.Join(repo, ".claude", "settings.json"), fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": %q}]}]
  }
}`, fmt.Sprintf("%q snapshot --agent claude", fakeBin)))
	writeFile(t, filepath.Join(home, ".codex", "hooks.json"), fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{"matcher": "startup|clear|compact", "hooks": [{"type": "command", "command": %q}]}],
    "SubagentStart": [{"matcher": "", "hooks": [{"type": "command", "command": %q}]}]
  }
}`, fmt.Sprintf("%q snapshot --agent codex", fakeBin), fmt.Sprintf("%q snapshot --agent codex --compact", fakeBin)))
	writeFile(t, filepath.Join(home, ".cursor", "hooks.json"), fmt.Sprintf(`{
  "version": 1,
  "hooks": {
    "sessionStart": [{"command": %q}],
    "subagentStart": [{"command": %q}]
  }
}`, fmt.Sprintf("%q snapshot --agent cursor", fakeBin), fmt.Sprintf("%q snapshot --agent cursor --compact", fakeBin)))
	writeFile(t, filepath.Join(home, ".gemini", "config", "plugins", "agent-fast", "hooks.json"), `{
  "agent-fast-snapshot": {
    "enabled": false,
    "SessionStart": [{"type": "command", "command": "\"/nonexistent/agent-fast\" snapshot --agent agy"}]
  }
}`)

	out.Reset()
	errBuf.Reset()
	code = runDoctor([]string{"--cwd", repo}, home, &out, &errBuf)
	if code != 1 {
		t.Fatalf("expected doctor warnings exit 1, got %d:\n%s", code, out.String())
	}
	for _, wantWarn := range []string{
		"fires on resume",
		"duplicate SessionStart hooks",
		"bust Codex ~40K sibling prefix cache",
		"is a permission gate (allow/deny), not context injection",
		"enabled: false",
		"configured binary not found: /nonexistent/agent-fast",
	} {
		if !strings.Contains(out.String(), wantWarn) {
			t.Errorf("doctor output missing expected warning %q:\n%s", wantWarn, out.String())
		}
	}

	// 3. Isolated-$HOME fallback discovers user-scope hooks in OS home without false duplicates.
	cleanRepo := t.TempDir()
	profileHome := t.TempDir()
	osHome := t.TempDir()
	writeFile(t, filepath.Join(cleanRepo, "go.mod"), "module example.com/clean\n\ngo 1.24\n")
	writeFile(t, filepath.Join(profileHome, ".gemini", "config", "plugins", "agent-fast", "hooks.json"), fmt.Sprintf(`{
  "agent-fast-snapshot": {
    "enabled": true,
    "SessionStart": [{"type": "command", "command": %q}]
  }
}`, fmt.Sprintf("%q snapshot --agent agy", fakeBin)))
	writeFile(t, filepath.Join(osHome, ".codex", "hooks.json"), fmt.Sprintf(`{
  "hooks": {
    "SessionStart": [{"matcher": "startup|clear|compact", "hooks": [{"type": "command", "command": %q}]}]
  }
}`, fmt.Sprintf("%q snapshot --agent codex", fakeBin)))
	writeFile(t, filepath.Join(osHome, ".gemini", "config", "plugins", "agent-fast", "hooks.json"), fmt.Sprintf(`{
  "agent-fast-snapshot": {
    "enabled": true,
    "SessionStart": [{"type": "command", "command": %q}]
  }
}`, fmt.Sprintf("%q snapshot --agent agy", fakeBin)))

	out.Reset()
	errBuf.Reset()
	code = runDoctorHomes([]string{"--cwd", cleanRepo}, []string{profileHome, osHome}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("expected isolated-HOME doctor exit 0, got %d:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "Antigravity  : ok") || !strings.Contains(out.String(), "Codex CLI    : ok") {
		t.Errorf("expected isolated-HOME doctor to discover both profile Antigravity and OS Codex:\n%s", out.String())
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
