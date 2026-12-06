package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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
	var mcpDoc struct {
		MCPServers map[string]struct {
			Command string                     `json:"command"`
			Args    []string                   `json:"args"`
			Tools   map[string]map[string]bool `json:"tools"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpRaw, &mcpDoc); err != nil {
		t.Fatalf("failed to parse mcp_config.json: %v", err)
	}
	fastSrv, ok := mcpDoc.MCPServers["fast"]
	if !ok {
		t.Fatalf("expected mcpServers.fast in mcp_config.json:\n%s", string(mcpRaw))
	}
	wantArgs := []string{"mcp", "--schema-compat", "minimal"}
	if !reflect.DeepEqual(fastSrv.Args, wantArgs) {
		t.Fatalf("mcp_config.json args = %v, want %v", fastSrv.Args, wantArgs)
	}
	if !fastSrv.Tools["batch_search"]["eager"] || !fastSrv.Tools["apply_edits"]["eager"] {
		t.Fatalf("expected eager tools in mcp_config.json:\n%s", string(mcpRaw))
	}

	hooksRaw, _ := os.ReadFile(filepath.Join(dir, "hooks.json"))
	var hooksDoc map[string]struct {
		Enabled      bool `json:"enabled"`
		SessionStart []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Timeout int    `json:"timeout"`
		} `json:"SessionStart"`
	}
	if err := json.Unmarshal(hooksRaw, &hooksDoc); err != nil {
		t.Fatalf("failed to parse hooks.json: %v", err)
	}
	spec, ok := hooksDoc["agent-fast-snapshot"]
	if !ok {
		t.Fatalf("expected agent-fast-snapshot key in hooks.json:\n%s", string(hooksRaw))
	}
	if !spec.Enabled {
		t.Fatalf("expected enabled: true on agent-fast-snapshot in hooks.json:\n%s", string(hooksRaw))
	}
	if len(spec.SessionStart) != 1 || !strings.Contains(spec.SessionStart[0].Command, "snapshot --agent agy") || spec.SessionStart[0].Timeout != 3 {
		t.Fatalf("unexpected SessionStart handler in hooks.json:\n%s", string(hooksRaw))
	}

	rulesRaw, _ := os.ReadFile(filepath.Join(dir, "rules", "AGENTS.md"))
	rules := string(rulesRaw)
	if len(rules) > 2600 {
		t.Errorf("rules/AGENTS.md bloated beyond 2600 B: %d B\n%s", len(rules), rules)
	}
	if strings.Contains(rules, "fuzzy") {
		t.Errorf("rules/AGENTS.md should not mention fuzzy:\n%s", rules)
	}
	for _, want := range []string{
		"codegraph: ready",
		"codegraph_explore",
		"read_file",
		">=2 searches",
		">10 KB spill",
		"stat-first",
		"batch_search",
		"rev-list",
		"grep",
		"worktree list",
		"stash list",
		"ls-tree",
		"merge-base",
		">=2 `edit_file`",
		">=2 `write_file`",
		"edit + verify",
		"2.0-2.7s/call",
		"apply_edits",
		"bestEffort: true",
		">=3 files",
		"atomic abort",
		"<=30s",
		"cargo check -p <crate>",
		"snapshotted workspace repo",
		"sibling repos",
		"rtk",
		"base SHA",
		"worktree path",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("expected rules/AGENTS.md to contain %q, got:\n%s", want, rules)
		}
	}
}

func TestWritePluginBundleToolSubset(t *testing.T) {
	dir := t.TempDir()
	if err := writePluginBundle(dir, "/usr/local/bin/agent-fast", []string{"batch_search"}); err != nil {
		t.Fatal(err)
	}
	mcpRaw, err := os.ReadFile(filepath.Join(dir, "mcp_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var mcpDoc struct {
		MCPServers map[string]struct {
			Args []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpRaw, &mcpDoc); err != nil {
		t.Fatalf("failed to parse mcp_config.json: %v", err)
	}
	wantArgs := []string{"mcp", "--schema-compat", "minimal", "--tools", "batch_search"}
	if !reflect.DeepEqual(mcpDoc.MCPServers["fast"].Args, wantArgs) {
		t.Fatalf("subset mcp_config.json args = %v, want %v", mcpDoc.MCPServers["fast"].Args, wantArgs)
	}

	rulesRaw, err := os.ReadFile(filepath.Join(dir, "rules", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	rules := string(rulesRaw)
	if strings.Contains(rules, "apply_edits") {
		t.Fatalf("did not expect apply_edits in batch_search-only rules:\n%s", rules)
	}
	if !strings.Contains(rules, "4. **Delegate cleanly to subagents**") {
		t.Fatalf("expected sequential guideline numbering when one tool is omitted:\n%s", rules)
	}
}
