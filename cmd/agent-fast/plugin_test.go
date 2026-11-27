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
	for _, want := range []string{
		"codegraph: ready",
		"codegraph_explore",
		"read_file",
		">=2 searches",
		">10 KB spill",
		"stat-first",
		"batch_search",
		">=2 `edit_file`",
		">=2 `write_file`",
		"edit + verify",
		"2.0-2.7s/call",
		"apply_edits",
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
