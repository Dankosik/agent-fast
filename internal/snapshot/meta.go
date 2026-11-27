package snapshot

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	makeTargetRe  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]*)\s*:(?:[^=]|$)`)
	cargoMemberRe = regexp.MustCompile(`"([^"]+)"|'([^']+)'`)
)

// ---------------------------------------------------------------------------
// gitRoot-aware project metadata, toolchains & 1-line docs pointer
// ---------------------------------------------------------------------------

type projectMetaResult struct {
	langLines []string
	toolsLine string
	docsLine  string
}

func probeProjectMeta(dir, gitRoot string, agent AgentFormat) projectMetaResult {
	searchDirs := []string{dir}
	if gitRoot != "" && !samePath(dir, gitRoot) {
		searchDirs = append(searchDirs, gitRoot)
	}

	var res projectMetaResult

	// 1. Go (go.mod)
	if raw, _, err := readFirstSmallFile(searchDirs, "go.mod", 8192); err == nil {
		var mod, goVer string
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(line, "module ") && mod == "" {
				mod = strings.TrimSpace(strings.TrimPrefix(line, "module "))
			} else if strings.HasPrefix(line, "go ") && goVer == "" {
				goVer = strings.TrimSpace(strings.TrimPrefix(line, "go "))
			}
			if mod != "" && goVer != "" {
				break
			}
		}
		if mod != "" {
			if goVer != "" {
				res.langLines = append(res.langLines, fmt.Sprintf("go: %s (go %s)", mod, goVer))
			} else {
				res.langLines = append(res.langLines, fmt.Sprintf("go: %s", mod))
			}
		}
	}

	// 2. Rust (Cargo.toml + [workspace].members up to 6 entries)
	if raw, _, err := readFirstSmallFile(searchDirs, "Cargo.toml", 8192); err == nil {
		isWS, members := parseCargoWorkspaceMembers(string(raw))
		if isWS {
			if len(members) > 0 {
				extra := ""
				if len(members) > 6 {
					extra = fmt.Sprintf(", +%d", len(members)-6)
					members = members[:6]
				}
				res.langLines = append(res.langLines, fmt.Sprintf("rust: cargo workspace [%s%s]", strings.Join(members, ", "), extra))
			} else {
				res.langLines = append(res.langLines, "rust: cargo workspace")
			}
		} else {
			res.langLines = append(res.langLines, "rust: cargo crate")
		}
	}

	// 3. Node (package.json + lockfile/packageManager + workspace)
	if nodeLine := probeNodeMeta(searchDirs); nodeLine != "" {
		res.langLines = append(res.langLines, nodeLine)
	}

	// 4. Python (pyproject.toml)
	if _, ok := findFirstRegularFile(searchDirs, "pyproject.toml"); ok {
		res.langLines = append(res.langLines, "python: pyproject.toml")
	}

	// 5. Tools (go.work, mise.toml, justfile, Taskfile.yml, Makefile targets, CI workflows)
	res.toolsLine = probeToolsMeta(searchDirs)

	// 6. 1-line docs pointer
	res.docsLine = probeDocsMeta(searchDirs, agent)

	return res
}

func parseCargoWorkspaceMembers(text string) (isWorkspace bool, members []string) {
	sc := bufio.NewScanner(strings.NewReader(text))
	inWorkspace := false
	collectingMembers := false
	var buf strings.Builder

	for sc.Scan() {
		line := stripTOMLComment(sc.Text())
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		if collectingMembers {
			buf.WriteString(" ")
			buf.WriteString(trimmed)
			if strings.ContainsRune(trimmed, ']') {
				collectingMembers = false
			}
			continue
		}

		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			sec := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if sec == "workspace" {
				isWorkspace = true
				inWorkspace = true
			} else {
				if strings.HasPrefix(sec, "workspace.") {
					isWorkspace = true
				}
				inWorkspace = false
			}
			continue
		}

		if inWorkspace && strings.HasPrefix(trimmed, "members") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "members"))
			if strings.HasPrefix(rest, "=") {
				val := strings.TrimSpace(strings.TrimPrefix(rest, "="))
				if idx := strings.IndexByte(val, '['); idx >= 0 {
					chunk := val[idx:]
					buf.WriteString(chunk)
					if !strings.ContainsRune(chunk, ']') {
						collectingMembers = true
					}
				}
			}
		}
	}

	if buf.Len() > 0 {
		raw := buf.String()
		if end := strings.IndexByte(raw, ']'); end >= 0 {
			raw = raw[:end+1]
		}
		matches := cargoMemberRe.FindAllStringSubmatch(raw, -1)
		for _, m := range matches {
			val := m[1]
			if val == "" {
				val = m[2]
			}
			if val != "" {
				members = append(members, val)
			}
		}
	}
	return isWorkspace, members
}

func stripTOMLComment(line string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '#' && !inDouble && !inSingle {
			return line[:i]
		}
	}
	return line
}

func probeNodeMeta(searchDirs []string) string {
	raw, _, pkgErr := readFirstSmallFile(searchDirs, "package.json", 32768)
	_, hasPnpmWS := findFirstRegularFile(searchDirs, "pnpm-workspace.yaml")

	pm := ""
	hasLockfile := false
	switch {
	case fileExistsInDirs(searchDirs, "pnpm-lock.yaml"):
		pm = "pnpm"
		hasLockfile = true
	case fileExistsInDirs(searchDirs, "bun.lock") || fileExistsInDirs(searchDirs, "bun.lockb"):
		pm = "bun"
		hasLockfile = true
	case fileExistsInDirs(searchDirs, "yarn.lock"):
		pm = "yarn"
		hasLockfile = true
	case fileExistsInDirs(searchDirs, "package-lock.json"):
		pm = "npm"
		hasLockfile = true
	}

	if pkgErr != nil && !hasPnpmWS && !hasLockfile {
		return ""
	}

	var pkg struct {
		PackageManager string            `json:"packageManager"`
		Workspaces     json.RawMessage   `json:"workspaces"`
		Scripts        map[string]string `json:"scripts"`
	}
	if pkgErr == nil {
		_ = json.Unmarshal(raw, &pkg)
	}

	if pm == "" && pkg.PackageManager != "" {
		cand := strings.ToLower(strings.TrimSpace(pkg.PackageManager))
		if idx := strings.IndexByte(cand, '@'); idx >= 0 {
			cand = cand[:idx]
		}
		switch cand {
		case "pnpm", "bun", "yarn", "npm":
			pm = cand
		}
	}
	if pm == "" && hasPnpmWS {
		pm = "pnpm"
	}
	if pm == "" {
		pm = "npm"
	}

	isWS := hasPnpmWS
	if !isWS {
		ws := bytes.TrimSpace(pkg.Workspaces)
		if len(ws) > 0 && !bytes.Equal(ws, []byte("null")) && !bytes.Equal(ws, []byte("[]")) && !bytes.Equal(ws, []byte("{}")) {
			isWS = true
		}
	}

	pmLabel := pm
	if isWS {
		pmLabel += " (workspace)"
	}

	if len(pkg.Scripts) > 0 {
		names := make([]string, 0, len(pkg.Scripts))
		for k := range pkg.Scripts {
			names = append(names, k)
		}
		sort.Strings(names)
		extra := ""
		if len(names) > 8 {
			extra = fmt.Sprintf(", +%d", len(names)-8)
			names = names[:8]
		}
		return fmt.Sprintf("node: %s | scripts: %s%s", pmLabel, strings.Join(names, ", "), extra)
	}
	return fmt.Sprintf("node: %s", pmLabel)
}

func probeToolsMeta(searchDirs []string) string {
	var items []string

	if fileExistsInDirs(searchDirs, "go.work") {
		items = append(items, "go.work")
	}
	if fileExistsInDirs(searchDirs, "mise.toml") {
		items = append(items, "mise.toml")
	} else if fileExistsInDirs(searchDirs, ".mise.toml") {
		items = append(items, ".mise.toml")
	}
	if fileExistsInDirs(searchDirs, "justfile") || fileExistsInDirs(searchDirs, "Justfile") || fileExistsInDirs(searchDirs, ".justfile") {
		items = append(items, "justfile")
	}
	if fileExistsInDirs(searchDirs, "Taskfile.yml") {
		items = append(items, "Taskfile.yml")
	} else if fileExistsInDirs(searchDirs, "Taskfile.yaml") {
		items = append(items, "Taskfile.yaml")
	}

	if raw, _, err := readFirstSmallFile(searchDirs, "Makefile", 16384); err == nil {
		targets := parseMakeTargets(raw, 8)
		if len(targets) > 0 {
			items = append(items, fmt.Sprintf("Makefile (%s)", strings.Join(targets, ", ")))
		} else {
			items = append(items, "Makefile")
		}
	}

	if wfCount := countCIWorkflows(searchDirs); wfCount > 0 {
		if wfCount == 1 {
			items = append(items, "ci (1 workflow)")
		} else {
			items = append(items, fmt.Sprintf("ci (%d workflows)", wfCount))
		}
	}

	if len(items) == 0 {
		return ""
	}
	return "tools: " + strings.Join(items, ", ")
}

func parseMakeTargets(raw []byte, maxTargets int) []string {
	var targets []string
	seen := make(map[string]struct{})
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		m := makeTargetRe.FindStringSubmatch(sc.Text())
		if len(m) < 2 {
			continue
		}
		t := m[1]
		if strings.HasPrefix(t, ".") {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		targets = append(targets, t)
		if len(targets) >= maxTargets {
			break
		}
	}
	return targets
}

func countCIWorkflows(searchDirs []string) int {
	for _, d := range searchDirs {
		entries, err := os.ReadDir(filepath.Join(d, ".github", "workflows"))
		if err != nil {
			continue
		}
		count := 0
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			lo := strings.ToLower(e.Name())
			if strings.HasSuffix(lo, ".yml") || strings.HasSuffix(lo, ".yaml") {
				count++
			}
		}
		if count > 0 {
			return count
		}
	}
	return 0
}

func probeDocsMeta(searchDirs []string, agent AgentFormat) string {
	var items []string

	if fileExistsInDirs(searchDirs, "README.md") {
		items = append(items, "README.md")
	}
	if agent != AgentClaude {
		if fileExistsInDirs(searchDirs, "AGENTS.md") {
			items = append(items, "AGENTS.md")
		}
		if fileExistsInDirs(searchDirs, "CLAUDE.md") {
			items = append(items, "CLAUDE.md")
		}
	}

	docDirs := []struct {
		parts []string
		label string
	}{
		{[]string{"docs"}, "docs/"},
		{[]string{"plans"}, "plans/"},
		{[]string{"specs"}, "specs/"},
		{[]string{".agents", "skills"}, ".agents/skills/"},
	}
	for _, dd := range docDirs {
		if n := countDirItems(searchDirs, dd.parts...); n > 0 {
			items = append(items, fmt.Sprintf("%s (%d)", dd.label, n))
		}
	}

	if len(items) == 0 {
		return ""
	}
	return "docs: " + strings.Join(items, ", ")
}

func fileExistsInDirs(dirs []string, name string) bool {
	_, ok := findFirstRegularFile(dirs, name)
	return ok
}

func findFirstRegularFile(dirs []string, name string) (string, bool) {
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
	}
	return "", false
}

func readFirstSmallFile(dirs []string, name string, maxBytes int64) ([]byte, string, error) {
	var lastErr error
	for _, d := range dirs {
		raw, err := readSmallFile(filepath.Join(d, name), maxBytes)
		if err == nil {
			return raw, d, nil
		}
		lastErr = err
	}
	return nil, "", lastErr
}
