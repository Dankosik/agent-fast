package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolSchemasStayCompact(t *testing.T) {
	srv := NewServer(Options{Version: "test"})
	defs := srv.ToolDefinitions()
	if len(defs) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(defs))
	}
	for _, d := range defs {
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > MaxSchemaBytes {
			t.Errorf("tool %q definition is %d bytes (limit %d bytes) — may trigger eager eviction", d.Name, len(raw), MaxSchemaBytes)
		}
	}
}

func TestStdioEndToEndNDJSON(t *testing.T) {
	dir := t.TempDir()
	fPath := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(fPath, []byte("hello old world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	searchFile := filepath.Join(dir, "static.txt")
	if err := os.WriteFile(searchFile, []byte("static needle line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apply_edits","arguments":{"cwd":` + mustJSON(t, dir) + `,"edits":[{"path":"hello.txt","hunks":[{"target":"old","replacement":"new"}]}]}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"batch_search","arguments":{"cwd":` + mustJSON(t, dir) + `,"queries":[{"type":"text","pattern":"static needle"}]}}}`,
	}

	var out bytes.Buffer
	srv := NewServer(Options{Version: "0.1.0", DefaultCwd: dir})
	if err := srv.Serve(context.Background(), strings.NewReader(strings.Join(requests, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}

	// Verify initialize + tools/list + edit + search results
	if !strings.Contains(lines[0], `"protocolVersion":"2025-03-26"`) {
		t.Errorf("unexpected init response: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"batch_search"`) || !strings.Contains(lines[1], `"apply_edits"`) {
		t.Errorf("unexpected tools/list response: %s", lines[1])
	}

	// Both tool calls may complete concurrently; inspect combined lines[2..3].
	combined := lines[2] + "\n" + lines[3]
	if !strings.Contains(combined, `"isError":false`) {
		t.Errorf("expected successful tool calls:\n%s", combined)
	}
	gotFile, _ := os.ReadFile(fPath)
	if string(gotFile) != "hello new world\n" {
		t.Fatalf("file was not updated: %q", string(gotFile))
	}
}

func TestToolsFilterRejectsDisabledTool(t *testing.T) {
	srv := NewServer(Options{Tools: []string{"batch_search"}})
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"apply_edits","arguments":{}}}` + "\n"
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(req), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `-32602`) {
		t.Fatalf("expected -32602 for disabled tool, got: %s", out.String())
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
