package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Dankosik/agent-fast/internal/edit"
	"github.com/Dankosik/agent-fast/internal/search"
)

const (
	ServerName             = "agent-fast"
	DefaultProtocolVersion = "2025-03-26"
)

var supportedProtocolVersions = map[string]struct{}{
	"2025-11-25": {},
	"2025-06-18": {},
	"2025-03-26": {},
	"2024-11-05": {},
}

// Options configures the Stdio MCP server.
type Options struct {
	Version      string
	Tools        []string // nil/empty = all tools
	MinimalMode  bool     // strip numeric/array range keywords for strict JSON Schema hosts
	DefaultCwd   string
	RootsTimeout time.Duration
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
