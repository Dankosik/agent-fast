package snapshot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMultiRootBuildAndWorkspaceDirs(t *testing.T) {
	// 1. Unit test HookPayload.WorkspaceDirs deduplication and priority.
	p := &HookPayload{
		Cwd:                 "/tmp/a",
		WorkspacePaths:      []string{"/tmp/a/", "/tmp/b", "  "},
		WorkspacePathsSnake: []string{"/tmp/b", "/tmp/c"},
		WorkspaceRoots:      []string{"/tmp/d"},
		WorkspaceRootsSnake: []string{"/tmp/c", "/tmp/e"},
	}
	got := p.WorkspaceDirs()
	want := []string{"/tmp/a", "/tmp/b", "/tmp/c", "/tmp/d", "/tmp/e"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("WorkspaceDirs() = %v, want %v", got, want)
	}

	// 2. Antigravity subagent with empty workspacePaths and valid cwd still succeeds.
	parent := t.TempDir()
	repoA := filepath.Join(parent, "repo-a")
	repoB := filepath.Join(parent, "repo-b")
	repoC := filepath.Join(parent, "repo-c")
	repoD := filepath.Join(parent, "repo-d")
	repoE := filepath.Join(parent, "repo-e")

	for _, r := range []string{repoA, repoB, repoC, repoD, repoE} {
		writeTestFile(t, filepath.Join(r, "README.md"), "# "+filepath.Base(r)+"\n")
		runGitTest(t, r, "init", "-b", "main")
		runGitTest(t, r, "add", "README.md")
		runGitTest(t, r, "commit", "-m", "init")
	}
	runGitTest(t, repoC, "checkout", "-b", "feat/x")
	writeTestFile(t, filepath.Join(repoC, "dirty.txt"), "x")

	subPayload := fmt.Sprintf(`{"cwd":%q,"workspacePaths":[],"conversationId":"sub-1"}`, repoA)
	subRaw := RunHook(context.Background(), strings.NewReader(subPayload), AgentAuto, "", DefaultOptions())
	if !strings.Contains(subRaw, "[Workspace Snapshot (at session start)] repo-a") {
		t.Fatalf("expected Antigravity subagent with empty workspacePaths to use cwd, got: %s", subRaw)
	}

	// 3. Multi-root RunHook emits compact "also:" for up to 3 secondary safe roots (+1 more for 4th).
	multiPayload := fmt.Sprintf(
		`{"cwd":%q,"workspacePaths":[%q,%q,%q,%q,%q,"/"],"conversationId":"multi-1"}`,
		repoA, repoA, repoB, repoC, repoD, repoE,
	)
	multiRaw := RunHook(context.Background(), strings.NewReader(multiPayload), AgentAgy, "", DefaultOptions())
	var agy struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(multiRaw), &agy); err != nil {
		t.Fatalf("failed to parse agy json: %v\n%s", err, multiRaw)
	}
	if len(agy.InjectSteps) != 1 {
		t.Fatalf("expected 1 injectStep, got: %s", multiRaw)
	}
	text := agy.InjectSteps[0].SystemMessage.SystemMessage
	if len(text) > 1500 {
		t.Fatalf("multi-root snapshot exceeded 1500 B: %d\n%s", len(text), text)
	}
	for _, wantSub := range []string{
		"[Workspace Snapshot (at session start)] repo-a",
		"also:",
		"repo-b (main, clean)",
		"repo-c (feat/x, 1 dirty)",
		"repo-d (main, clean)",
		"+1 more",
	} {
		if !strings.Contains(text, wantSub) {
			t.Errorf("multi-root snapshot missing %q:\n%s", wantSub, text)
		}
	}
	if strings.Contains(text, "repo-e") {
		t.Errorf("multi-root snapshot should cap secondary roots at 3:\n%s", text)
	}

	// 4. Empty payload & empty fallback -> fail-open "{}".
	emptyOut := RunHook(context.Background(), strings.NewReader(`{"workspacePaths":[]}`), AgentAgy, "", DefaultOptions())
	if emptyOut != "{}\n" {
		t.Fatalf("expected fail-open '{}\\n', got %q", emptyOut)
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

func TestParseAgentFormatAndHookOutputContracts(t *testing.T) {
	parseCases := []struct {
		in   string
		want AgentFormat
		ok   bool
	}{
		{"", AgentAuto, true},
		{"auto", AgentAuto, true},
		{"agy", AgentAgy, true},
		{"antigravity", AgentAgy, true},
		{"claude", AgentClaude, true},
		{"claude-code", AgentClaude, true},
		{"codex", AgentCodex, true},
		{"cursor", AgentCursor, true},
		{"gemini", AgentGemini, true},
		{"gemini-cli", AgentGemini, true},
		{"opencode", AgentOpenCode, true},
		{"open-code", AgentOpenCode, true},
		{"qwen", AgentQwen, true},
		{"qwen-code", AgentQwen, true},
		{"plain", AgentPlain, true},
		{"text", AgentPlain, true},
		{"unknown", "", false},
	}
	for _, tc := range parseCases {
		got, ok := ParseAgentFormat(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseAgentFormat(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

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
			agent: AgentGemini,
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
					t.Fatalf("unexpected gemini payload: %s", raw)
				}
			},
		},
		{
			agent: AgentQwen,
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
					t.Fatalf("unexpected qwen payload: %s", raw)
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
		{
			agent: AgentOpenCode,
			check: func(t *testing.T, raw string) {
				if raw != "hello\n" {
					t.Fatalf("expected plain text for opencode, got %q", raw)
				}
			},
		},
		{
			agent: AgentPlain,
			check: func(t *testing.T, raw string) {
				if raw != "hello\n" {
					t.Fatalf("expected plain text, got %q", raw)
				}
			},
		},
	}

	for _, tc := range cases {
		raw := FormatHookOutput(tc.agent, "hello")
		tc.check(t, raw)
	}

	// Empty output contracts.
	if got := FormatHookOutput(AgentOpenCode, ""); got != "" {
		t.Fatalf("expected empty string for opencode empty output, got %q", got)
	}
	if got := FormatHookOutput(AgentQwen, ""); got != "{}\n" {
		t.Fatalf("expected '{}\\n' for qwen empty output, got %q", got)
	}

	// SubagentStart event name propagation via RunHook.
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "README.md"), "# Sub\n")
	payload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SubagentStart"}`, dir)
	opts := DefaultOptions()
	opts.Compact = true
	raw := RunHook(context.Background(), strings.NewReader(payload), AgentClaude, "", opts)
	var subResp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(raw), &subResp); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, raw)
	}
	if subResp.HookSpecificOutput.HookEventName != "SubagentStart" {
		t.Fatalf("expected hookEventName=SubagentStart, got %q", subResp.HookSpecificOutput.HookEventName)
	}
	if len(subResp.HookSpecificOutput.AdditionalContext) == 0 || len(subResp.HookSpecificOutput.AdditionalContext) > DefaultCompactMaxBytes {
		t.Fatalf("unexpected compact additionalContext length: %d", len(subResp.HookSpecificOutput.AdditionalContext))
	}
}

func TestHookResumeForkFilterDetectAgentAndFastPlainStdin(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/hooktest\n\ngo 1.24\n")

	// 1. source=resume/fork and trigger=resume/fork must fail-open empty to preserve prompt cache.
	for _, src := range []string{"resume", "fork"} {
		payload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SessionStart","source":%q}`, dir, src)
		got := RunHook(context.Background(), strings.NewReader(payload), AgentClaude, "", DefaultOptions())
		if got != "{}\n" {
			t.Fatalf("source=%s expected empty fail-open '{}\\n', got %q", src, got)
		}
		trigPayload := fmt.Sprintf(`{"projectDir":%q,"sessionId":"s1","hookEventName":"SessionStart","trigger":%q}`, dir, src)
		gotTrig := RunHook(context.Background(), strings.NewReader(trigPayload), AgentGemini, "", DefaultOptions())
		if gotTrig != "{}\n" {
			t.Fatalf("trigger=%s expected empty fail-open '{}\\n', got %q", src, gotTrig)
		}
	}
	// source=startup emits session-start header; source=compact emits post-compaction header.
	startupPayload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SessionStart","source":"startup"}`, dir)
	if got := RunHook(context.Background(), strings.NewReader(startupPayload), AgentCodex, "", DefaultOptions()); !strings.Contains(got, "[Workspace Snapshot (at session start)]") {
		t.Fatalf("source=startup expected session-start snapshot, got %q", got)
	}
	compactPayload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SessionStart","source":"compact"}`, dir)
	if got := RunHook(context.Background(), strings.NewReader(compactPayload), AgentCodex, "", DefaultOptions()); !strings.Contains(got, "[Workspace Snapshot (after compaction)]") {
		t.Fatalf("source=compact expected post-compaction snapshot, got %q", got)
	}
	// SubagentStart SkipAgentTypes filters matching agent_type (case-insensitive) while keeping others.
	skipOpts := DefaultOptions()
	skipOpts.Compact = true
	skipOpts.SkipAgentTypes = []string{"Bash", "Quick"}
	skipPayload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SubagentStart","agent_type":"bash"}`, dir)
	if got := RunHook(context.Background(), strings.NewReader(skipPayload), AgentClaude, "", skipOpts); got != "{}\n" {
		t.Fatalf("expected SkipAgentTypes to skip bash subagent, got %q", got)
	}
	keepPayload := fmt.Sprintf(`{"cwd":%q,"session_id":"s1","hook_event_name":"SubagentStart","agent_type":"Explore"}`, dir)
	if got := RunHook(context.Background(), strings.NewReader(keepPayload), AgentClaude, "", skipOpts); !strings.Contains(got, "Workspace Snapshot") {
		t.Fatalf("expected non-skipped agent_type Explore to emit snapshot, got %q", got)
	}

	// 2. DetectAgent must not misclassify Codex/Qwen/generic snake_case payloads as AgentClaude.
	detectCases := []struct {
		name    string
		payload HookPayload
		want    AgentFormat
	}{
		{"cursor", HookPayload{CursorVersion: "1.0", SessionID: "s"}, AgentCursor},
		{"agy", HookPayload{ConversationID: "c1"}, AgentAgy},
		{"codex-transcript", HookPayload{SessionID: "s1", TranscriptPath: "/Users/me/.codex/sessions/x.jsonl"}, AgentCodex},
		{"qwen-transcript", HookPayload{SessionID: "s1", TranscriptPath: "/Users/me/.qwen/chats/x.json"}, AgentQwen},
		{"gemini-project-dir", HookPayload{ProjectDir: "/tmp/proj", SessionIDCamel: "s1", HookEventName: "SessionStart", Trigger: "startup"}, AgentGemini},
		{"gemini-transcript", HookPayload{SessionID: "s1", TranscriptPath: "/Users/me/.gemini/tmp/x.json"}, AgentGemini},
		{"claude-transcript", HookPayload{SessionID: "s1", TranscriptPath: "/Users/me/.claude/projects/x.jsonl"}, AgentClaude},
		{"claude-perm-mode", HookPayload{SessionID: "s1", PermissionMode: "default"}, AgentClaude},
		{"generic-snake", HookPayload{SessionID: "s1", HookEventNameSnake: "SessionStart"}, AgentQwen},
	}
	for _, tc := range detectCases {
		if got := tc.payload.DetectAgent(); got != tc.want {
			t.Errorf("DetectAgent(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	// 3. Explicit --cwd + plain/opencode must NOT block 250ms waiting on an open idle stdin pipe.
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	for _, ag := range []AgentFormat{AgentPlain, AgentOpenCode} {
		start := time.Now()
		got := RunHook(context.Background(), pr, ag, dir, DefaultOptions())
		elapsed := time.Since(start)
		if !strings.Contains(got, "[Workspace Snapshot (at session start)]") {
			t.Fatalf("%s expected snapshot output, got %q", ag, got)
		}
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("%s stalled waiting on idle stdin pipe: %v", ag, elapsed)
		}
	}
}
