package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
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
	NewCwd                string   `json:"new_cwd"`
	NewCwdCamel           string   `json:"newCwd"`
	OldCwd                string   `json:"old_cwd"`
	OldCwdCamel           string   `json:"oldCwd"`
	ProjectDir            string   `json:"projectDir"`
	ProjectDirSnake       string   `json:"project_dir"`
	WorkspaceRoot         string   `json:"workspaceRoot"`
	WorkspaceRootSnake    string   `json:"workspace_root"`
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

	add(p.NewCwd)
	add(p.NewCwdCamel)
	add(p.Cwd)
	add(p.WorkspaceRoot)
	add(p.WorkspaceRootSnake)
	add(p.ProjectDir)
	add(p.ProjectDirSnake)
	for _, list := range [][]string{p.WorkspacePaths, p.WorkspacePathsSnake, p.WorkspaceRoots, p.WorkspaceRootsSnake} {
		for _, item := range list {
			add(item)
		}
	}
	return dirs
}

// OldCwdDir returns the previous working directory on CwdChanged payloads, if any.
func (p *HookPayload) OldCwdDir() string {
	if p == nil {
		return ""
	}
	if s := strings.TrimSpace(p.OldCwd); s != "" {
		return s
	}
	return strings.TrimSpace(p.OldCwdCamel)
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
	if p.CursorVersion != "" || len(p.WorkspaceRootsSnake) > 0 || p.WorkspaceRootSnake != "" {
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
// in hookSpecificOutput.hookEventName so SubagentStart/PostCompact/CwdChanged
// hooks validate cleanly.
func FormatHookOutputForEvent(agent AgentFormat, eventName string, text string) string {
	return FormatHookOutputWithEnv(agent, eventName, text, nil)
}

// FormatHookOutputWithEnv wraps snapshot text and optional session env vars
// (used by Cursor sessionStart) in the target host's JSON contract.
func FormatHookOutputWithEnv(agent AgentFormat, eventName string, text string, env map[string]string) string {
	text = strings.TrimSpace(text)
	ev := strings.TrimSpace(eventName)
	if ev == "" {
		ev = "SessionStart"
	}

	// Cursor's subagentStart is a permission gate (allow/deny), not a context-injection hook.
	// Always fail safe with {"permission":"allow"} so legacy subagentStart configs never block.
	if agent == AgentCursor && strings.EqualFold(ev, "subagentStart") {
		return "{\"permission\":\"allow\"}\n"
	}

	if agent == AgentPlain || agent == AgentOpenCode {
		if text == "" {
			return ""
		}
		return text + "\n"
	}
	if text == "" && !(agent == AgentCursor && len(env) > 0) {
		return "{}\n"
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
		cursorPayload := map[string]any{}
		if text != "" {
			cursorPayload["additional_context"] = text
		}
		if len(env) > 0 {
			cursorPayload["env"] = env
		}
		payload = cursorPayload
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

// RunHook executes the complete fail-open SessionStart/SubagentStart/PostCompact/CwdChanged flow.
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
		switch {
		case strings.EqualFold(eventName, "PostCompact"):
			opts.PostCompact = true
			opts.IncludeGitDetails = true
		case strings.EqualFold(eventName, "CwdChanged"):
			opts.CwdChanged = true
			opts.Compact = true
		}
		if subType := payload.SubagentType(); subType != "" && shouldSkipAgentType(subType, opts.SkipAgentTypes) {
			return FormatHookOutputForEvent(agent, eventName, "")
		}
	}
	if agent == AgentAuto || agent == "" {
		agent = AgentAgy
	}
	if opts.Agent == "" || opts.Agent == AgentAuto {
		opts.Agent = agent
	}
	if len(roots) == 0 {
		if fb := strings.TrimSpace(fallbackCwd); fb != "" {
			roots = []string{fb}
		} else if hasPayload {
			// Guard against host bugs that omit cwd in valid hook JSON (e.g. Claude
			// clear/compact). Never fall back to os.Getwd() on Antigravity where the
			// hook process runs inside the plugin directory instead of the workspace.
			if envDir := hostProjectDirEnv(agent); envDir != "" {
				roots = []string{envDir}
			} else if agent != AgentAgy && strings.TrimSpace(opts.ProcessCwd) != "" {
				roots = []string{strings.TrimSpace(opts.ProcessCwd)}
			}
		}
	}
	if len(roots) == 0 {
		return FormatHookOutputForEvent(agent, eventName, "")
	}

	// Cursor subagentStart is a permission gate, not context injection — skip snapshot work.
	if agent == AgentCursor && strings.EqualFold(eventName, "subagentStart") {
		return FormatHookOutputForEvent(agent, eventName, "")
	}

	var cursorEnv map[string]string
	if opts.ExportEnv {
		safeRoots := filterSafeRoots(roots)
		if len(safeRoots) > 0 {
			exportEnv := BuildExportEnv(safeRoots[0])
			envFile := strings.TrimSpace(opts.ClaudeEnvFile)
			if envFile == "" && agent == AgentClaude {
				envFile = strings.TrimSpace(os.Getenv("CLAUDE_ENV_FILE"))
			}
			if envFile != "" {
				_ = WriteClaudeEnvFile(envFile, exportEnv)
			}
			if agent == AgentCursor {
				cursorEnv = exportEnv
			}
		}
	}

	// On CwdChanged, stay completely silent (0 prompt tokens) when still inside the
	// same git root / worktree; emit a compact snapshot only on repo/worktree switches.
	if opts.CwdChanged && hasPayload && payload != nil {
		if oldDir := payload.OldCwdDir(); oldDir != "" {
			safeRoots := filterSafeRoots(roots)
			if len(safeRoots) == 0 || sameWorkspaceScope(oldDir, safeRoots[0]) {
				return FormatHookOutputWithEnv(agent, eventName, "", cursorEnv)
			}
		}
	}

	text := BuildMulti(ctx, roots, opts)
	return FormatHookOutputWithEnv(agent, eventName, text, cursorEnv)
}

func hostProjectDirEnv(agent AgentFormat) string {
	switch agent {
	case AgentClaude:
		return strings.TrimSpace(os.Getenv("CLAUDE_PROJECT_DIR"))
	case AgentGemini:
		return strings.TrimSpace(os.Getenv("GEMINI_PROJECT_DIR"))
	default:
		return ""
	}
}

func sameWorkspaceScope(oldDir, newDir string) bool {
	if samePath(oldDir, newDir) {
		return true
	}
	oldRoot := findGitRoot(oldDir)
	newRoot := findGitRoot(newDir)
	if oldRoot != "" && newRoot != "" {
		return samePath(oldRoot, newRoot)
	}
	return false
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
