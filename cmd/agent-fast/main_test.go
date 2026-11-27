package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWritePluginBundle(t *testing.T) {
	dir := t.TempDir()
	if err := writePluginBundle(dir, "/usr/local/bin/agent-fast", []string{"batch_search", "apply_edits"}); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"plugin.json", "mcp_config.json", "hooks.json", filepath.Join("rules", "AGENTS.md")} {
		p := filepath.Join(dir, rel)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing generated file %s: %v", rel, err)
		}
		if strings.HasSuffix(rel, ".json") {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatalf("invalid JSON in %s: %v", rel, err)
			}
		}
	}

	mcpRaw, _ := os.ReadFile(filepath.Join(dir, "mcp_config.json"))
	if !strings.Contains(string(mcpRaw), `"eager": true`) {
		t.Fatalf("expected eager tools in mcp_config.json:\n%s", string(mcpRaw))
	}

	hooksRaw, _ := os.ReadFile(filepath.Join(dir, "hooks.json"))
	if !strings.Contains(string(hooksRaw), `snapshot --agent agy`) {
		t.Fatalf("expected SessionStart snapshot hook:\n%s", string(hooksRaw))
	}
}
