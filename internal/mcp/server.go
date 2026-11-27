package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dankosik/agent-fast/internal/edit"
	"github.com/Dankosik/agent-fast/internal/search"
)

const (
	ServerName             = "agent-fast"
	DefaultProtocolVersion = "2025-03-26"
	MaxSchemaBytes         = 1280
)

var supportedProtocolVersions = map[string]struct{}{
	"2025-11-25": {},
	"2025-06-18": {},
	"2025-03-26": {},
	"2024-11-05": {},
}

// AllTools lists every MCP tool supported by this server.
var AllTools = []string{"batch_search", "apply_edits"}

// Options configures the Stdio MCP server.
type Options struct {
	Version      string
	Tools        []string // nil/empty = all tools
	MinimalMode  bool     // strip numeric/array range keywords for strict JSON Schema hosts
	DefaultCwd   string
	RootsTimeout time.Duration
}

// ToolDefinition matches MCP tools/list entries.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
}

// ParseToolsFilter validates a comma-separated list of tool names.
func ParseToolsFilter(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	valid := map[string]bool{}
	for _, t := range AllTools {
		valid[t] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			return nil, fmt.Errorf("invalid empty tool name in %q (valid: %s)", raw, strings.Join(AllTools, ", "))
		}
		if !valid[name] {
			return nil, fmt.Errorf("unknown tool %q (valid: %s)", name, strings.Join(AllTools, ", "))
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one tool required (valid: %s)", strings.Join(AllTools, ", "))
	}
	return out, nil
}

// Server handles MCP JSON-RPC 2.0 requests over stdio.
type Server struct {
	version      string
	enabledTools map[string]bool
	toolOrder    []string
	minimalMode  bool
	defaultCwd   string
	rootsTimeout time.Duration

	writeMu          sync.Mutex
	useContentLength bool
	out              io.Writer

	stateMu             sync.Mutex
	clientSupportsRoots bool
	workspaceRoots      []string
	rootsFetched        bool
	rootsSeq            int
	pendingRoots        map[string]chan []string
}

// NewServer creates a configured MCP server instance.
func NewServer(opts Options) *Server {
	ver := opts.Version
	if ver == "" {
		ver = "0.1.0"
	}
	order := opts.Tools
	if len(order) == 0 {
		order = AllTools
	}
	enabled := make(map[string]bool, len(order))
	for _, name := range order {
		enabled[name] = true
	}
	cwd := opts.DefaultCwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	rt := opts.RootsTimeout
	if rt <= 0 {
		rt = 800 * time.Millisecond
	}
	return &Server{
		version:      ver,
		enabledTools: enabled,
		toolOrder:    order,
		minimalMode:  opts.MinimalMode,
		defaultCwd:   cwd,
		rootsTimeout: rt,
		pendingRoots: make(map[string]chan []string),
	}
}

// ToolDefinitions returns the compact tool definitions served by tools/list.
func (s *Server) ToolDefinitions() []ToolDefinition {
	defs := make([]ToolDefinition, 0, len(s.toolOrder))
	for _, name := range s.toolOrder {
		var d ToolDefinition
		switch name {
		case "batch_search":
			d = batchSearchDefinition()
		case "apply_edits":
			d = applyEditsDefinition()
		default:
			continue
		}
		if s.minimalMode {
			d.InputSchema = stripRangeKeywords(d.InputSchema)
		}
		defs = append(defs, d)
	}
	return defs
}

// Serve runs the stdio JSON-RPC loop until r reaches EOF or ctx is canceled.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s.out = w
	br := bufio.NewReaderSize(r, 1024*1024)
	var wg sync.WaitGroup

	for {
		if ctx.Err() != nil {
			break
		}
		frame, clFraming, err := readFrame(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// Ignore malformed empty framing on closed pipe.
			break
		}
		s.writeMu.Lock()
		s.useContentLength = clFraming
		s.writeMu.Unlock()

		var msg rpcMessage
		if err := json.Unmarshal(frame, &msg); err != nil {
			_ = s.sendError(json.RawMessage("null"), -32700, "Parse error: "+err.Error())
			continue
		}

		// Handle client response to our server->client roots/list request.
		if msg.Method == "" && len(msg.ID) > 0 {
			s.handleClientResponse(msg)
			continue
		}

		// Notifications have no ID; handle synchronously and emit nothing.
		isNotification := len(bytes.TrimSpace(msg.ID)) == 0
		if isNotification {
			s.handleNotification(msg.Method)
			continue
		}

		switch msg.Method {
		case "initialize":
			s.handleInitialize(msg)
		case "ping":
			_ = s.sendResult(msg.ID, map[string]any{})
		case "tools/list":
			_ = s.sendResult(msg.ID, map[string]any{"tools": s.ToolDefinitions()})
		case "tools/call":
			wg.Add(1)
			go func(m rpcMessage) {
				defer wg.Done()
				s.handleToolCall(ctx, m)
			}(msg)
		default:
			_ = s.sendError(msg.ID, -32601, fmt.Sprintf("Method not found: %s", msg.Method))
		}
	}

	wg.Wait()
	return nil
}

func (s *Server) handleInitialize(msg rpcMessage) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Roots *json.RawMessage `json:"roots"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(msg.Params, &params)

	protoVer := DefaultProtocolVersion
	if _, ok := supportedProtocolVersions[params.ProtocolVersion]; ok {
		protoVer = params.ProtocolVersion
	}

	s.stateMu.Lock()
	s.clientSupportsRoots = params.Capabilities.Roots != nil
	s.stateMu.Unlock()

	_ = s.sendResult(msg.ID, map[string]any{
		"protocolVersion": protoVer,
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":    ServerName,
			"version": s.version,
		},
	})
}

func (s *Server) handleNotification(method string) {
	if method == "notifications/roots/list_changed" {
		s.stateMu.Lock()
		s.rootsFetched = false
		s.stateMu.Unlock()
	}
}

func (s *Server) handleClientResponse(msg rpcMessage) {
	var idStr string
	if err := json.Unmarshal(msg.ID, &idStr); err != nil {
		return
	}

	s.stateMu.Lock()
	ch, ok := s.pendingRoots[idStr]
	if ok {
		delete(s.pendingRoots, idStr)
	}
	s.stateMu.Unlock()
	if !ok {
		return
	}

	var parsed struct {
		Roots []struct {
			URI string `json:"uri"`
		} `json:"roots"`
	}
	var paths []string
	if msg.Error == nil && json.Unmarshal(msg.Result, &parsed) == nil {
		for _, r := range parsed.Roots {
			if p := fileURIToPath(r.URI); p != "" {
				paths = append(paths, p)
			}
		}
	}

	s.stateMu.Lock()
	if len(paths) > 0 {
		s.workspaceRoots = paths
	}
	s.rootsFetched = true
	s.stateMu.Unlock()

	ch <- paths
}

func (s *Server) resolveWorkspaceCwd(ctx context.Context, explicitCwd string) string {
	if strings.TrimSpace(explicitCwd) != "" {
		return explicitCwd
	}

	s.stateMu.Lock()
	if len(s.workspaceRoots) > 0 && s.rootsFetched {
		root := s.workspaceRoots[0]
		s.stateMu.Unlock()
		return root
	}
	canRequest := s.clientSupportsRoots && s.out != nil
	if !canRequest {
		fallback := s.defaultCwd
		if len(s.workspaceRoots) > 0 {
			fallback = s.workspaceRoots[0]
		}
		s.stateMu.Unlock()
		return fallback
	}

	s.rootsSeq++
	reqID := fmt.Sprintf("agent-fast-roots-%d", s.rootsSeq)
	ch := make(chan []string, 1)
	s.pendingRoots[reqID] = ch
	s.stateMu.Unlock()

	_ = s.sendOutgoing(rpcRequest{
		JSONRPC: "2.0",
		ID:      reqID,
		Method:  "roots/list",
	})

	timer := time.NewTimer(s.rootsTimeout)
	defer timer.Stop()

	select {
	case paths := <-ch:
		if len(paths) > 0 {
			return paths[0]
		}
	case <-timer.C:
		s.stateMu.Lock()
		delete(s.pendingRoots, reqID)
		s.stateMu.Unlock()
	case <-ctx.Done():
		s.stateMu.Lock()
		delete(s.pendingRoots, reqID)
		s.stateMu.Unlock()
	}

	return s.defaultCwd
}

func (s *Server) handleToolCall(ctx context.Context, msg rpcMessage) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		_ = s.sendError(msg.ID, -32602, "Invalid params: "+err.Error())
		return
	}
	if !s.enabledTools[params.Name] {
		_ = s.sendError(msg.ID, -32602, fmt.Sprintf("Unknown or disabled tool: %s", params.Name))
		return
	}

	rawArgs := params.Arguments
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage("{}")
	}

	var text string
	var isError bool

	switch params.Name {
	case "batch_search":
		var in search.Input
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			text = "Error: invalid arguments for batch_search: " + err.Error()
			isError = true
		} else {
			cwd := s.resolveWorkspaceCwd(ctx, in.Cwd)
			res := search.Run(ctx, in, cwd)
			text, isError = res.Text, res.IsError
		}
	case "apply_edits":
		var in edit.Input
		if err := json.Unmarshal(rawArgs, &in); err != nil {
			text = "Error: invalid arguments for apply_edits: " + err.Error()
			isError = true
		} else {
			cwd := s.resolveWorkspaceCwd(ctx, in.Cwd)
			res := edit.Run(ctx, in, cwd)
			text, isError = res.Text, res.IsError
		}
	default:
		_ = s.sendError(msg.ID, -32602, "Unknown tool: "+params.Name)
		return
	}

	_ = s.sendResult(msg.ID, map[string]any{
		"content": []map[string]any{
			{
				"type": "text",
				"text": text,
			},
		},
		"isError": isError,
	})
}

func (s *Server) sendResult(id json.RawMessage, result any) error {
	return s.sendOutgoing(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *Server) sendError(id json.RawMessage, code int, message string) error {
	return s.sendOutgoing(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
}

func (s *Server) sendOutgoing(payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.out == nil {
		return errors.New("output stream not attached")
	}
	if s.useContentLength {
		header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))
		if _, err := io.WriteString(s.out, header); err != nil {
			return err
		}
		_, err = s.out.Write(data)
		return err
	}
	data = append(data, '\n')
	_, err = s.out.Write(data)
	return err
}

// readFrame reads either a Content-Length framed payload or a single NDJSON line.
func readFrame(br *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := br.ReadString('\n')
		if err != nil && len(line) == 0 {
			return nil, false, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err != nil {
				return nil, false, err
			}
			continue
		}
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return []byte(trimmed), false, nil
		}
		// Header-based Content-Length framing
		contentLen := -1
		curLine := trimmed
		for {
			lower := strings.ToLower(curLine)
			if strings.HasPrefix(lower, "content-length:") {
				v := strings.TrimSpace(curLine[len("content-length:"):])
				if n, pErr := strconv.Atoi(v); pErr == nil {
					contentLen = n
				}
			}
			next, rErr := br.ReadString('\n')
			if rErr != nil && len(next) == 0 {
				return nil, true, rErr
			}
			curLine = strings.TrimSpace(next)
			if curLine == "" {
				break
			}
		}
		if contentLen < 0 || contentLen > 64*1024*1024 {
			return nil, true, fmt.Errorf("invalid Content-Length: %d", contentLen)
		}
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err != nil {
			return nil, true, err
		}
		return body, true, nil
	}
}

func fileURIToPath(rawURI string) string {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		return ""
	}
	return filepath.Clean(p)
}

// --- Compact <=1280 B MCP tool schemas ---

func batchSearchDefinition() ToolDefinition {
	return ToolDefinition{
		Name:        "batch_search",
		Description: "Run 1-20 text/regex/glob/fuzzy/read-only git queries concurrently (<=8.8KB inline).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cwd": map[string]any{"type": "string", "description": "Workspace dir."},
				"queries": map[string]any{
					"type":     "array",
					"minItems": 1,
					"maxItems": 20,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"type":          map[string]any{"type": "string", "enum": []string{"text", "regex", "glob", "fuzzy", "git"}},
							"pattern":       map[string]any{"type": "string"},
							"path":          map[string]any{"type": "string"},
							"glob":          map[string]any{"type": "string"},
							"fileType":      map[string]any{"type": "string"},
							"multiline":     map[string]any{"type": "boolean"},
							"outputMode":    map[string]any{"type": "string", "enum": []string{"content", "files_with_matches", "count"}},
							"sortBy":        map[string]any{"type": "string", "enum": []string{"path", "mtime"}},
							"caseSensitive": map[string]any{"type": "boolean"},
							"contextLines":  map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
							"maxResults":    map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
						},
						"required": []string{"type", "pattern"},
					},
				},
				"maxChars": map[string]any{"type": "integer", "minimum": 500, "maximum": 8800},
			},
			"required": []string{"queries"},
		},
	}
}

func applyEditsDefinition() ToolDefinition {
	return ToolDefinition{
		Name:        "apply_edits",
		Description: "Atomic or bestEffort multi-file/multi-hunk edits + optional inline verify (<=8.8KB).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"cwd": map[string]any{"type": "string", "description": "Workspace dir."},
				"edits": map[string]any{
					"type":     "array",
					"minItems": 1,
					"maxItems": 50,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path": map[string]any{"type": "string"},
							"hunks": map[string]any{
								"type": "array",
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"target":      map[string]any{"type": "string"},
										"replacement": map[string]any{"type": "string"},
										"startLine":   map[string]any{"type": "integer", "minimum": 1},
										"endLine":     map[string]any{"type": "integer", "minimum": 1},
										"replaceAll":  map[string]any{"type": "boolean"},
									},
									"required": []string{"target", "replacement"},
								},
							},
							"create":    map[string]any{"type": "string"},
							"overwrite": map[string]any{"type": "boolean"},
						},
						"required": []string{"path"},
					},
				},
				"dryRun":           map[string]any{"type": "boolean"},
				"bestEffort":       map[string]any{"type": "boolean"},
				"verify":           map[string]any{"type": "string", "description": "Optional post-edit shell check."},
				"verifyTimeoutSec": map[string]any{"type": "integer", "minimum": 1, "maximum": 120},
				"maxVerifyChars":   map[string]any{"type": "integer", "minimum": 300, "maximum": 7500},
			},
			"required": []string{"edits"},
		},
	}
}

var rangeKeywords = map[string]bool{
	"minimum":          true,
	"maximum":          true,
	"exclusiveMinimum": true,
	"exclusiveMaximum": true,
	"minItems":         true,
	"maxItems":         true,
	"minLength":        true,
	"maxLength":        true,
}

func stripRangeKeywords(node map[string]any) map[string]any {
	out := make(map[string]any, len(node))
	for k, v := range node {
		if rangeKeywords[k] {
			continue
		}
		switch tv := v.(type) {
		case map[string]any:
			if k == "properties" {
				props := make(map[string]any, len(tv))
				for pk, pv := range tv {
					if pm, ok := pv.(map[string]any); ok {
						props[pk] = stripRangeKeywords(pm)
					} else {
						props[pk] = pv
					}
				}
				out[k] = props
			} else {
				out[k] = stripRangeKeywords(tv)
			}
		default:
			out[k] = v
		}
	}
	return out
}
