package search

import (
	"fmt"
	"strings"

	"github.com/Dankosik/agent-fast/internal/budget"
)

// --- Stat-first git diff / show compaction ---

type diffFileStat struct {
	path   string
	adds   int
	dels   int
	binary bool
}

func isGitDiffSubcommand(pattern string) bool {
	tokens, err := splitShellTokens(pattern)
	if err != nil || len(tokens) == 0 {
		return false
	}
	if tokens[0] == "git" {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "diff", "show":
		return true
	case "stash":
		return len(tokens) > 1 && tokens[1] == "show"
	default:
		return false
	}
}

// compactGitDiff scans an already-captured git diff/show payload in Go and,
// when it exceeds maxBytes, prepends a compact per-file (+A/-D) summary
// (capped to ~35% of maxBytes) before truncating the diff body in the
// remaining budget. Guarantees len(out) <= maxBytes and valid UTF-8.
func compactGitDiff(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(raw) <= maxBytes {
		return raw
	}
	if maxBytes < 120 {
		return budget.TruncateUTF8(raw, maxBytes)
	}

	files := parseDiffGitStats(raw)
	if len(files) == 0 {
		return budget.TruncateUTF8(raw, maxBytes)
	}

	summaryBudget := (maxBytes * 35) / 100
	var sb strings.Builder
	if len(files) == 1 {
		sb.WriteString("[diff summary: 1 file]")
	} else {
		fmt.Fprintf(&sb, "[diff summary: %d files]", len(files))
	}

	included := 0
	for i, f := range files {
		var entry string
		if f.binary && f.adds == 0 && f.dels == 0 {
			entry = fmt.Sprintf("\n  %s (binary)", f.path)
		} else {
			entry = fmt.Sprintf("\n  %s (+%d/-%d)", f.path, f.adds, f.dels)
		}
		remainingAfter := len(files) - (i + 1)
		needed := len(entry)
		if remainingAfter > 0 {
			needed += len(fmt.Sprintf("\n  ... (+%d more files)", remainingAfter))
		}
		if sb.Len()+needed > summaryBudget {
			if included == 0 {
				return budget.TruncateUTF8(raw, maxBytes)
			}
			fmt.Fprintf(&sb, "\n  ... (+%d more files)", len(files)-included)
			break
		}
		sb.WriteString(entry)
		included++
	}

	summary := sb.String()
	bodyBudget := maxBytes - len(summary) - 2
	if bodyBudget < 64 {
		return budget.TruncateUTF8(raw, maxBytes)
	}

	body := budget.TruncateUTF8(raw, bodyBudget)
	out := summary + "\n\n" + body
	if len(out) > maxBytes {
		return budget.TruncateUTF8(out, maxBytes)
	}
	return out
}

func parseDiffGitStats(raw string) []diffFileStat {
	var files []diffFileStat
	var cur *diffFileStat
	inHunk := false

	rem := raw
	for len(rem) > 0 {
		var line string
		if nl := strings.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = ""
		}
		line = strings.TrimSuffix(line, "\r")

		if strings.HasPrefix(line, "diff --git ") {
			files = append(files, diffFileStat{path: parseDiffGitPath(line)})
			cur = &files[len(files)-1]
			inHunk = false
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			continue
		}
		if !inHunk {
			if strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch" {
				cur.binary = true
				continue
			}
			if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
				continue
			}
		}
		if strings.HasPrefix(line, "+") {
			cur.adds++
		} else if strings.HasPrefix(line, "-") {
			cur.dels++
		}
	}
	return files
}

func parseDiffGitPath(line string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "diff --git "))
	if rest == "" {
		return ""
	}
	// Exact fast path for unquoted "a/<p> b/<p>" (handles spaces and "/b/" in <p>).
	if strings.HasPrefix(rest, "a/") && len(rest) >= 5 && (len(rest)-5)%2 == 0 {
		half := (len(rest) - 5) / 2
		if rest[2+half:2+half+3] == " b/" && rest[2:2+half] == rest[2+half+3:] {
			return rest[2 : 2+half]
		}
	}
	// Quoted paths (embedded quotes/tabs or core.quotePath=true).
	if strings.HasPrefix(rest, `"`) {
		if toks, err := splitShellTokens(rest); err == nil && len(toks) >= 2 {
			a := strings.TrimPrefix(toks[0], "a/")
			b := strings.TrimPrefix(toks[1], "b/")
			if a == b {
				return b
			}
			return a + " -> " + b
		}
	}
	// Renamed or copied paths: "a/<old> b/<new>".
	if strings.HasPrefix(rest, "a/") {
		if idx := strings.LastIndex(rest, " b/"); idx >= 2 {
			a := rest[2:idx]
			b := rest[idx+3:]
			if a == b {
				return b
			}
			return a + " -> " + b
		}
	}
	// Fallback for --no-prefix ("<p> <p>" or "<old> <new>").
	if len(rest) >= 3 && (len(rest)-1)%2 == 0 {
		half := (len(rest) - 1) / 2
		if rest[half] == ' ' && rest[:half] == rest[half+1:] {
			return rest[:half]
		}
	}
	fields := strings.Fields(rest)
	if len(fields) > 0 {
		return strings.TrimPrefix(fields[len(fields)-1], "b/")
	}
	return rest
}
