package snapshot

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildWorkspaceSnapshot(t *testing.T) {
	dir := t.TempDir()
	// Create sample project files and git repo
	if err := os.MkdirAll(filepath.Join(dir, "cmd", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".codegraph"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"demo","scripts":{"test":"vitest","build":"tsc"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(".PHONY: build test\nbuild:\n\tgo build\ntest:\n\tgo test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "app", "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Initialize git repo
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("add", "go.mod")
	run("commit", "-m", "initial commit")

	out := Build(context.Background(), dir, DefaultOptions())
	if out == "" {
		t.Fatal("expected non-empty snapshot")
	}
	if len(out) > 1500 {
		t.Fatalf("snapshot exceeded 1500 bytes: %d", len(out))
	}
	for _, want := range []string{
		"git: main",
		"initial commit",
		"codegraph: indexed",
		"go: example.com/demo (go 1.24)",
		"npm scripts: build, test",
		"make targets: build, test",
		"cmd/ [app/]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("snapshot missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "node_modules") {
		t.Errorf("snapshot should ignore node_modules:\n%s", out)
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
}

func TestReadPayloadNonBlockingNoEOF(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	go func() {
		_, _ = pw.Write([]byte(`{"cwd":"/tmp/demo","conversationId":"abc"}`))
		// Deliberately keep pipe open without EOF!
	}()

	start := time.Now()
	p, ok := ReadPayloadNonBlocking(pr, 2*time.Second)
	elapsed := time.Since(start)
	if !ok || p == nil || p.Cwd != "/tmp/demo" {
		t.Fatalf("expected decoded payload, got ok=%v payload=%+v", ok, p)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("ReadPayloadNonBlocking stalled waiting for EOF: %v", elapsed)
	}
	if got := p.DetectAgent(); got != AgentAgy {
		t.Fatalf("expected AgentAgy, got %q", got)
	}
}

func TestFormatHookOutputContracts(t *testing.T) {
	cases := []struct {
		agent AgentFormat
		check func(t *testing.T, raw string)
	}{
		{
			agent: AgentAgy,
			check: func(t *testing.T, raw string) {
				var m struct {
					InjectSteps []struct {
						SystemMessage struct {
							SystemMessage string `json:"systemMessage"`
						} `json:"systemMessage"`
					} `json:"injectSteps"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if len(m.InjectSteps) != 1 || m.InjectSteps[0].SystemMessage.SystemMessage != "hello" {
					t.Fatalf("unexpected agy payload: %s", raw)
				}
			},
		},
		{
			agent: AgentClaude,
			check: func(t *testing.T, raw string) {
				var m struct {
					HookSpecificOutput struct {
						HookEventName     string `json:"hookEventName"`
						AdditionalContext string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.HookSpecificOutput.HookEventName != "SessionStart" || m.HookSpecificOutput.AdditionalContext != "hello" {
					t.Fatalf("unexpected claude payload: %s", raw)
				}
			},
		},
		{
			agent: AgentCodex,
			check: func(t *testing.T, raw string) {
				var m struct {
					HookSpecificOutput struct {
						HookEventName     string `json:"hookEventName"`
						AdditionalContext string `json:"additionalContext"`
					} `json:"hookSpecificOutput"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.HookSpecificOutput.HookEventName != "SessionStart" || m.HookSpecificOutput.AdditionalContext != "hello" {
					t.Fatalf("unexpected codex payload: %s", raw)
				}
			},
		},
		{
			agent: AgentCursor,
			check: func(t *testing.T, raw string) {
				var m struct {
					AdditionalContext string `json:"additional_context"`
				}
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					t.Fatal(err)
				}
				if m.AdditionalContext != "hello" {
					t.Fatalf("unexpected cursor payload: %s", raw)
				}
			},
		},
	}

	for _, tc := range cases {
		raw := FormatHookOutput(tc.agent, "hello")
		tc.check(t, raw)
	}
}
