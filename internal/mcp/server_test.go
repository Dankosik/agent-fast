package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestToolSchemasStayCompact(t *testing.T) {
	for _, tc := range []struct {
		name    string
		minimal bool
	}{
		{name: "standard", minimal: false},
		{name: "minimal", minimal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(Options{Version: "test", MinimalMode: tc.minimal})
			defs := srv.ToolDefinitions()
			if len(defs) != 2 {
				t.Fatalf("expected 2 tools, got %d", len(defs))
			}

			totalBytes := 0
			byName := map[string]ToolDefinition{}
			for _, d := range defs {
				raw, err := json.Marshal(d)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%s schema %s = %d bytes", tc.name, d.Name, len(raw))
				totalBytes += len(raw)
				if len(raw) > MaxSchemaBytes {
					t.Errorf("%s tool %q definition is %d bytes (limit %d bytes) — may trigger eager eviction", tc.name, d.Name, len(raw), MaxSchemaBytes)
				}
				if tc.minimal {
					for kw := range rangeKeywords {
						if strings.Contains(string(raw), `"`+kw+`":`) {
							t.Errorf("minimal %q schema still contains range keyword %q:\n%s", d.Name, kw, string(raw))
						}
					}
				}
				byName[d.Name] = d
			}
			t.Logf("%s schema total = %d bytes", tc.name, totalBytes)

			// Verify batch_search pruned schema and contextLines without maximum.
			bs := byName["batch_search"]
			wantBSDesc := "Run 1-20 text/regex/glob/read-only git queries concurrently (<=8.8KB inline)."
			if bs.Description != wantBSDesc {
				t.Errorf("batch_search description = %q, want %q", bs.Description, wantBSDesc)
			}
			bsProps := bs.InputSchema["properties"].(map[string]any)
			if _, ok := bsProps["maxChars"]; ok {
				t.Errorf("batch_search schema should not expose pruned property maxChars")
			}
			qItems := bsProps["queries"].(map[string]any)["items"].(map[string]any)
			qProps := qItems["properties"].(map[string]any)
			if _, ok := qProps["sortBy"]; ok {
				t.Errorf("batch_search query schema should not expose pruned property sortBy")
			}
			typeEnum := qProps["type"].(map[string]any)["enum"].([]string)
			wantEnum := []string{"text", "regex", "glob", "git"}
			if !reflect.DeepEqual(typeEnum, wantEnum) {
				t.Errorf("batch_search type enum = %v, want %v", typeEnum, wantEnum)
			}
			ctxSchema := qProps["contextLines"].(map[string]any)
			if _, hasMax := ctxSchema["maximum"]; hasMax {
				t.Errorf("%s batch_search contextLines must not declare maximum keyword: %v", tc.name, ctxSchema)
			}
			if !tc.minimal {
				if minVal, ok := ctxSchema["minimum"]; !ok || minVal != 0 {
					t.Errorf("standard batch_search contextLines expected minimum=0, got %v", ctxSchema)
				}
			}

			// Verify apply_edits pruned schema.
			ae := byName["apply_edits"]
			wantAEDesc := "Atomic or bestEffort (>=3 files) multi-file/multi-hunk edits + inline verify (<=8.8KB)."
			if ae.Description != wantAEDesc {
				t.Errorf("apply_edits description = %q, want %q", ae.Description, wantAEDesc)
			}
			aeProps := ae.InputSchema["properties"].(map[string]any)
			for _, pruned := range []string{"dryRun", "maxVerifyChars"} {
				if _, ok := aeProps[pruned]; ok {
					t.Errorf("apply_edits schema should not expose pruned property %q", pruned)
				}
			}
		})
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

func TestBackwardsCompatibleToolArguments(t *testing.T) {
	dir := t.TempDir()
	var linesBuf strings.Builder
	for i := 1; i <= 30; i++ {
		if i == 15 {
			fmt.Fprintf(&linesBuf, "line%02d COMPAT_NEEDLE\n", i)
		} else {
			fmt.Fprintf(&linesBuf, "line%02d padding\n", i)
		}
	}
	ctxFile := filepath.Join(dir, "compat_ctx.txt")
	if err := os.WriteFile(ctxFile, []byte(linesBuf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	editFile := filepath.Join(dir, "keep_me.txt")
	if err := os.WriteFile(editFile, []byte("original value\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"batch_search","arguments":{"cwd":` + mustJSON(t, dir) + `,"maxChars":1500,"queries":[{"type":"text","path":"compat_ctx.txt","pattern":"COMPAT_NEEDLE","contextLines":20},{"type":"fuzzy","pattern":"compat ctx"},{"type":"glob","pattern":"*.txt","sortBy":"mtime"}]}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apply_edits","arguments":{"cwd":` + mustJSON(t, dir) + `,"dryRun":true,"maxVerifyChars":1000,"edits":[{"path":"keep_me.txt","hunks":[{"target":"original","replacement":"mutated"}]}]}}}`,
	}

	var out bytes.Buffer
	srv := NewServer(Options{Version: "test", DefaultCwd: dir})
	if err := srv.Serve(context.Background(), strings.NewReader(strings.Join(requests, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}

	respLines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(respLines) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(respLines), out.String())
	}

	type rpcResp struct {
		ID     int `json:"id"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	byID := map[int]rpcResp{}
	for _, line := range respLines {
		var r rpcResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response %s: %v", line, err)
		}
		byID[r.ID] = r
	}

	// Verify batch_search clamped contextLines:20 cleanly and still honored fuzzy/sortBy/maxChars.
	bsResp := byID[1]
	if bsResp.Result.IsError || len(bsResp.Result.Content) == 0 {
		t.Fatalf("batch_search with contextLines=20 & legacy fields failed: %+v", bsResp)
	}
	bsText := bsResp.Result.Content[0].Text
	for _, want := range []string{"line05", "line15", "line25", "compat_ctx.txt"} {
		if !strings.Contains(bsText, want) {
			t.Errorf("batch_search output missing %q:\n%s", want, bsText)
		}
	}
	for _, reject := range []string{"line04", "line26"} {
		if strings.Contains(bsText, reject) {
			t.Errorf("batch_search contextLines=20 was not clamped to 10 (found %q):\n%s", reject, bsText)
		}
	}

	// Verify apply_edits dryRun:true succeeded without modifying file on disk.
	aeResp := byID[2]
	if aeResp.Result.IsError || len(aeResp.Result.Content) == 0 {
		t.Fatalf("apply_edits with legacy dryRun=true failed: %+v", aeResp)
	}
	gotBytes, err := os.ReadFile(editFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != "original value\n" {
		t.Fatalf("apply_edits dryRun=true unexpectedly modified file: %q", string(gotBytes))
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
