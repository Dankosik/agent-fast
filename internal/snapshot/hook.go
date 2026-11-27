package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// AgentFormat selects the SessionStart stdout JSON contract.
type AgentFormat string

const (
	AgentAuto   AgentFormat = "auto"
	AgentAgy    AgentFormat = "agy"
	AgentClaude AgentFormat = "claude"
	AgentCodex  AgentFormat = "codex"
	AgentCursor AgentFormat = "cursor"
	AgentPlain  AgentFormat = "plain"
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
	case "plain", "text":
		return AgentPlain, true
	default:
		return "", false
	}
}

// HookPayload captures common fields across Antigravity, Claude Code, Codex, and Cursor.
type HookPayload struct {
	Cwd                   string   `json:"cwd"`
	WorkspacePaths        []string `json:"workspacePaths"`
	WorkspacePathsSnake   []string `json:"workspace_paths"`
	WorkspaceRoots        []string `json:"workspaceRoots"`
	WorkspaceRootsSnake   []string `json:"workspace_roots"`
	ConversationID        string   `json:"conversationId"`
	SessionID             string   `json:"session_id"`
	CursorVersion         string   `json:"cursor_version"`
	HookEventName         string   `json:"hookEventName"`
	HookEventNameSnake    string   `json:"hook_event_name"`
	ArtifactDirectoryPath string   `json:"artifactDirectoryPath"`
}

// WorkspaceDir returns the first non-empty workspace directory from the hook payload.
func (p *HookPayload) WorkspaceDir() string {
	if s := strings.TrimSpace(p.Cwd); s != "" {
		return s
	}
	for _, list := range [][]string{p.WorkspacePaths, p.WorkspacePathsSnake, p.WorkspaceRoots, p.WorkspaceRootsSnake} {
		for _, item := range list {
			if s := strings.TrimSpace(item); s != "" {
				return s
			}
		}
	}
	return ""
}

// DetectAgent infers the calling host from payload field naming conventions.
func (p *HookPayload) DetectAgent() AgentFormat {
	if p.CursorVersion != "" || len(p.WorkspaceRootsSnake) > 0 {
		return AgentCursor
	}
	if p.ConversationID != "" || len(p.WorkspacePaths) > 0 || p.ArtifactDirectoryPath != "" || p.HookEventName != "" {
		return AgentAgy
	}
	if p.SessionID != "" || p.HookEventNameSnake != "" {
		return AgentClaude
	}
	return AgentAgy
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

// FormatHookOutput wraps snapshot text in the exact SessionStart JSON schema
// expected by the target coding agent. Returns "{}\n" when text is empty.
func FormatHookOutput(agent AgentFormat, text string) string {
	text = strings.TrimSpace(text)
	if agent == AgentPlain {
		if text == "" {
			return ""
		}
		return text + "\n"
	}
	if text == "" {
		return "{}\n"
	}

	var payload any
	switch agent {
	case AgentClaude, AgentCodex:
		payload = map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "SessionStart",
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

// RunHook executes the complete fail-open SessionStart flow.
func RunHook(ctx context.Context, stdin io.Reader, agent AgentFormat, fallbackCwd string, opts Options) string {
	payload, hasPayload := ReadPayloadNonBlocking(stdin, 250*time.Millisecond)
	workspaceDir := strings.TrimSpace(fallbackCwd)
	if hasPayload && payload != nil {
		if d := payload.WorkspaceDir(); d != "" {
			workspaceDir = d
		}
		if agent == AgentAuto {
			agent = payload.DetectAgent()
		}
	}
	if agent == AgentAuto {
		agent = AgentAgy
	}
	if workspaceDir == "" {
		return FormatHookOutput(agent, "")
	}
	text := Build(ctx, workspaceDir, opts)
	return FormatHookOutput(agent, text)
}
