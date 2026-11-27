package mcp

import (
	"fmt"
	"strings"
)

const MaxSchemaBytes = 1280

// AllTools lists every MCP tool supported by this server.
var AllTools = []string{"batch_search", "apply_edits"}

// ToolDefinition matches MCP tools/list entries.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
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
