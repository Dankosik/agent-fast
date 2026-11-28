package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"time"
)

// AgentFormat selects the SessionStart stdout output contract and any host-specific
// snapshot delta formatting.
type AgentFormat string

const (
	AgentAuto   AgentFormat = "auto"
	AgentAgy    AgentFormat = "agy"
	AgentClaude AgentFormat = "claude"
	AgentCodex  AgentFormat = "codex"
	AgentCursor AgentFormat = "cursor"
	// AgentGemini emits Gemini CLI's hookSpecificOutput SessionStart JSON schema.
	AgentGemini AgentFormat = "gemini"
	// AgentOpenCode emits plain text on stdout so a minimal OpenCode JS plugin shim
	// can capture and inject the snapshot directly without extra JSON parsing.
	AgentOpenCode AgentFormat = "opencode"
	// AgentQwen emits Qwen Code's hookSpecificOutput SessionStart JSON schema.
	AgentQwen  AgentFormat = "qwen"
	AgentPlain AgentFormat = "plain"
)

// ParseAgentFormat validates and normalizes a --agent flag value.
func ParseAgentFormat(raw string) (AgentFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return AgentAuto, true
	case "agy", "antigravity":
		return AgentAgy, true
	case "claude", "claude-code":
		return AgentClaude, true
	case "codex":
		return AgentCodex, true
	case "cursor":
		return AgentCursor, true
	case "gemini", "gemini-cli":
		return AgentGemini, true
	case "opencode", "open-code":
		return AgentOpenCode, true
	case "qwen", "qwen-code":
		return AgentQwen, true
	case "plain", "text":
		return AgentPlain, true
	default:
		return "", false
	}
}

// HookPayload captures common fields across Antigravity, Claude Code, Codex,
// Cursor, Gemini CLI, and Qwen Code SessionStart/SubagentStart hook payloads.
type HookPayload struct {
	Cwd                   string   `json:"cwd"`
	ProjectDir            string   `json:"projectDir"`
	ProjectDirSnake       string   `json:"project_dir"`
	WorkspacePaths        []string `json:"workspacePaths"`
	WorkspacePathsSnake   []string `json:"workspace_paths"`
	WorkspaceRoots        []string `json:"workspaceRoots"`
	WorkspaceRootsSnake   []string `json:"workspace_roots"`
	ConversationID        string   `json:"conversationId"`
	SessionID             string   `json:"session_id"`
	SessionIDCamel        string   `json:"sessionId"`
	CursorVersion         string   `json:"cursor_version"`
	HookEventName         string   `json:"hookEventName"`
	HookEventNameSnake    string   `json:"hook_event_name"`
	ArtifactDirectoryPath string   `json:"artifactDirectoryPath"`
	Source                string   `json:"source"`
	Trigger               string   `json:"trigger"`
	TranscriptPath        string   `json:"transcript_path"`
	PermissionMode        string   `json:"permission_mode"`
	AgentType             string   `json:"agent_type"`
	AgentTypeCamel        string   `json:"agentType"`
}

// WorkspaceDirs returns all unique non-empty workspace directories from the hook
// payload, preserving order with cwd first if present.
func (p *HookPayload) WorkspaceDirs() []string {
	if p == nil {
		return nil
	}
	var dirs []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		key := canonicalPath(s)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		dirs = append(dirs, s)
	}

	add(p.Cwd)
	add(p.ProjectDir)
	add(p.ProjectDirSnake)
	for _, list := range [][]string{p.WorkspacePaths, p.WorkspacePathsSnake, p.WorkspaceRoots, p.WorkspaceRootsSnake} {
		for _, item := range list {
			add(item)
		}
	}
	return dirs
}

// WorkspaceDir returns the first non-empty workspace directory from the hook payload.
func (p *HookPayload) WorkspaceDir() string {
	dirs := p.WorkspaceDirs()
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
}

// EventName returns the hook event name declared in the payload, if any.
func (p *HookPayload) EventName() string {
	if p == nil {
		return ""
	}
	if s := strings.TrimSpace(p.HookEventNameSnake); s != "" {
		return s
	}
	return strings.TrimSpace(p.HookEventName)
}

// LifecycleSource returns the normalized startup/lifecycle trigger across hosts
// ("source" on Claude/Codex, "trigger" on Gemini CLI/Qwen Code).
func (p *HookPayload) LifecycleSource() string {
	if p == nil {
		return ""
	}
	if s := strings.TrimSpace(p.Source); s != "" {
		return s
	}
	return strings.TrimSpace(p.Trigger)
}

// SubagentType returns the subagent type declared in SubagentStart payloads, if any.
func (p *HookPayload) SubagentType() string {
	if p == nil {
		return ""
	}
	if s := strings.TrimSpace(p.AgentType); s != "" {
		return s
	}
	return strings.TrimSpace(p.AgentTypeCamel)
}

// DetectAgent infers the calling host from payload field naming conventions.
// Avoids activating Claude-only delta omissions unless a positive Claude signal
// is present (transcript_path under .claude/ or permission_mode), so Codex,
// Gemini CLI, and Qwen payloads never lose git status / dirty / commits under --agent auto.
func (p *HookPayload) DetectAgent() AgentFormat {
	if p == nil {
		return AgentAgy
	}
	if p.CursorVersion != "" || len(p.WorkspaceRootsSnake) > 0 {
		return AgentCursor
	}
	if p.ConversationID != "" || len(p.WorkspacePaths) > 0 || p.ArtifactDirectoryPath != "" {
		return AgentAgy
	}
	if hasPathSegment(p.TranscriptPath, ".codex") {
		return AgentCodex
	}
	if hasPathSegment(p.TranscriptPath, ".qwen") {
		return AgentQwen
	}
	if hasPathSegment(p.TranscriptPath, ".gemini") || p.ProjectDir != "" || p.ProjectDirSnake != "" || (p.Trigger != "" && p.SessionIDCamel != "") {
		return AgentGemini
	}
	if hasPathSegment(p.TranscriptPath, ".claude") || strings.TrimSpace(p.PermissionMode) != "" {
		return AgentClaude
	}
	if p.HookEventName != "" {
		return AgentAgy
	}
	if p.SessionID != "" || p.HookEventNameSnake != "" {
		return AgentQwen
	}
	return AgentAgy
}

func hasPathSegment(p, seg string) bool {
	if p == "" {
		return false
	}
	slash := strings.ReplaceAll(p, "\\", "/")
	return strings.Contains(slash, "/"+seg+"/") || strings.HasPrefix(slash, seg+"/")
}

// ReadPayloadNonBlocking reads a single JSON object from r without hanging if
// the parent host keeps stdin open without sending EOF.
func ReadPayloadNonBlocking(r io.Reader, timeout time.Duration) (*HookPayload, bool) {
	if r == nil {
		return nil, false
	}
	if timeout <= 0 {
		timeout = 250 * time.Millisecond
	}

	type result struct {
		payload *HookPayload
		ok      bool
	}
	ch := make(chan result, 1)

	go func() {
		dec := json.NewDecoder(io.LimitReader(r, 256*1024))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			ch <- result{}
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			ch <- result{}
			return
		}
		var p HookPayload
		if err := json.Unmarshal(trimmed, &p); err != nil {
			ch <- result{}
			return
		}
		ch <- result{payload: &p, ok: true}
	}()

	select {
	case res := <-ch:
		return res.payload, res.ok
	case <-time.After(timeout):
		return nil, false
	}
}

// FormatHookOutput wraps snapshot text in the exact SessionStart schema expected
// by the target coding agent. Returns "{}\n" when text is empty (or "" for
// AgentPlain and AgentOpenCode).
func FormatHookOutput(agent AgentFormat, text string) string {
	return FormatHookOutputForEvent(agent, "SessionStart", text)
}

// FormatHookOutputForEvent wraps snapshot text for the given hook event name
// (defaulting to "SessionStart" when eventName is empty). For hosts using
// hookSpecificOutput (Claude Code, Codex CLI, Qwen Code), eventName is echoed
// in hookSpecificOutput.hookEventName so SubagentStart hooks validate cleanly.
func FormatHookOutputForEvent(agent AgentFormat, eventName string, text string) string {
	text = strings.TrimSpace(text)
	if agent == AgentPlain || agent == AgentOpenCode {
		if text == "" {
			return ""
		}
		return text + "\n"
	}
	if text == "" {
		return "{}\n"
	}

	ev := strings.TrimSpace(eventName)
	if ev == "" {
		ev = "SessionStart"
	}

	var payload any
	switch agent {
	case AgentClaude, AgentCodex, AgentGemini, AgentQwen:
		payload = map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     ev,
				"additionalContext": text,
			},
		}
	case AgentCursor:
		payload = map[string]any{
			"additional_context": text,
		}
	default: // AgentAgy
		payload = map[string]any{
			"injectSteps": []map[string]any{
				{
					"systemMessage": map[string]any{
						"systemMessage": text,
					},
				},
			},
		}
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return "{}\n"
	}
	return string(raw) + "\n"
}

// RunHook executes the complete fail-open SessionStart/SubagentStart flow.
func RunHook(ctx context.Context, stdin io.Reader, agent AgentFormat, fallbackCwd string, opts Options) string {
	var (
		payload    *HookPayload
		hasPayload bool
	)
	// Skip stdin polling when called directly with an explicit --cwd and non-hook format
	// (plain/opencode), avoiding a 250 ms idle-pipe stall under wrappers that leave stdin open.
	skipStdin := (agent == AgentPlain || agent == AgentOpenCode) && strings.TrimSpace(fallbackCwd) != ""
	if !skipStdin {
		payload, hasPayload = ReadPayloadNonBlocking(stdin, 250*time.Millisecond)
	}

	var roots []string
	eventName := "SessionStart"
	if hasPayload && payload != nil {
		roots = payload.WorkspaceDirs()
		if ev := payload.EventName(); ev != "" {
			eventName = ev
		}
		if agent == AgentAuto || agent == "" {
			agent = payload.DetectAgent()
		}
		// Never re-inject on resume/fork: the session already carries its prefix cache.
		switch strings.ToLower(payload.LifecycleSource()) {
		case "resume", "fork":
			return FormatHookOutputForEvent(agent, eventName, "")
		case "compact":
			opts.PostCompact = true
		}
		if subType := payload.SubagentType(); subType != "" && shouldSkipAgentType(subType, opts.SkipAgentTypes) {
			return FormatHookOutputForEvent(agent, eventName, "")
		}
	}
	if len(roots) == 0 {
		if fb := strings.TrimSpace(fallbackCwd); fb != "" {
			roots = []string{fb}
		}
	}
	if agent == AgentAuto || agent == "" {
		agent = AgentAgy
	}
	if opts.Agent == "" || opts.Agent == AgentAuto {
		opts.Agent = agent
	}
	if len(roots) == 0 {
		return FormatHookOutputForEvent(agent, eventName, "")
	}
	text := BuildMulti(ctx, roots, opts)
	return FormatHookOutputForEvent(agent, eventName, text)
}

func shouldSkipAgentType(subType string, skipList []string) bool {
	if len(skipList) == 0 {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(subType))
	if want == "" {
		return false
	}
	for _, s := range skipList {
		if strings.ToLower(strings.TrimSpace(s)) == want {
			return true
		}
	}
	return false
}

func canonicalPath(p string) string {
	clean := filepath.Clean(p)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = filepath.Clean(resolved)
	}
	return clean
}
