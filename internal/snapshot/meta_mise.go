package snapshot

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var miseIgnoredTools = map[string]struct{}{
	"go":     {},
	"golang": {},
	"rust":   {},
	"node":   {},
	"nodejs": {},
	"python": {},
	"bun":    {},
	"pnpm":   {},
	"yarn":   {},
	"npm":    {},
}

// ---------------------------------------------------------------------------
// mise.toml ([tasks] and key [tools]) parser
// ---------------------------------------------------------------------------

func parseMiseToml(raw []byte, hasJustfile bool) (kind string, shown []string, extra int) {
	var tasks []string
	var tools []string
	seenTasks := make(map[string]struct{})
	seenTools := make(map[string]struct{})

	addTask := func(name string) {
		name = sanitizeRepoText(unquoteTOMLKey(name), 40)
		if name == "" || strings.HasPrefix(name, "_") {
			return
		}
		if _, ok := seenTasks[name]; ok {
			return
		}
		seenTasks[name] = struct{}{}
		tasks = append(tasks, name)
	}
	addTool := func(rawKey string) {
		name := sanitizeRepoText(normalizeMiseToolName(rawKey), 40)
		if name == "" {
			return
		}
		if hasJustfile && name == "just" {
			return
		}
		if _, skip := miseIgnoredTools[strings.ToLower(name)]; skip {
			return
		}
		if _, ok := seenTools[name]; ok {
			return
		}
		seenTools[name] = struct{}{}
		tools = append(tools, name)
	}

	section := ""
	tripleQuote := ""
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		rawLine := sc.Text()
		if tripleQuote != "" {
			tripleQuote = updateTripleQuoteState(rawLine, tripleQuote, false)
			continue
		}
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			switch {
			case sec == "tasks":
				section = "tasks"
			case strings.HasPrefix(sec, "tasks."):
				section = ""
				if seg, ok := singleTOMLSubkey(strings.TrimPrefix(sec, "tasks.")); ok {
					addTask(seg)
				}
			case sec == "tools":
				section = "tools"
			case strings.HasPrefix(sec, "tools."):
				section = ""
				if seg, ok := singleTOMLSubkey(strings.TrimPrefix(sec, "tools.")); ok {
					addTool(seg)
				}
			default:
				section = ""
			}
			continue
		}
		nextTriple := updateTripleQuoteState(rawLine, "", false)
		if section != "" {
			if eq := indexUnquotedChar(line, '='); eq > 0 {
				key := firstTOMLKeySegment(strings.TrimSpace(line[:eq]))
				if key != "" {
					if section == "tasks" {
						addTask(key)
					} else if section == "tools" {
						addTool(key)
					}
				}
			}
		}
		if nextTriple != "" {
			tripleQuote = nextTriple
		}
	}

	if len(tasks) > 0 {
		s, e := prioritizeNames(tasks, 6)
		return "tasks", s, e
	}
	if len(tools) > 0 {
		s, e := prioritizeNames(tools, 4)
		return "tools", s, e
	}
	return "", nil, 0
}

func singleTOMLSubkey(rest string) (string, bool) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	if rest[0] == '"' || rest[0] == '\'' {
		q := rest[0]
		end := strings.IndexByte(rest[1:], q)
		if end < 0 {
			return "", false
		}
		if strings.TrimSpace(rest[end+2:]) != "" {
			return "", false // nested subtable like [tools."github:foo/bar".platforms]
		}
		return rest[1 : end+1], true
	}
	if strings.ContainsRune(rest, '.') {
		return "", false
	}
	return rest, true
}

func firstTOMLKeySegment(k string) string {
	k = strings.TrimSpace(k)
	if k == "" {
		return ""
	}
	if k[0] == '"' || k[0] == '\'' {
		q := k[0]
		for i := 1; i < len(k); i++ {
			if q == '"' && k[i] == '\\' && i+1 < len(k) {
				i++
				continue
			}
			if k[i] == q {
				return k[1:i]
			}
		}
		return ""
	}
	if dot := strings.IndexByte(k, '.'); dot >= 0 {
		return strings.TrimSpace(k[:dot])
	}
	return k
}

func unquoteTOMLKey(k string) string {
	k = strings.TrimSpace(k)
	if len(k) >= 2 && ((k[0] == '"' && k[len(k)-1] == '"') || (k[0] == '\'' && k[len(k)-1] == '\'')) {
		return k[1 : len(k)-1]
	}
	return k
}

func indexUnquotedChar(s string, target byte) int {
	inDouble := false
	inSingle := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		default:
			if s[i] == target && !inDouble && !inSingle {
				return i
			}
		}
	}
	return -1
}

func normalizeMiseToolName(rawKey string) string {
	k := unquoteTOMLKey(rawKey)
	for _, pref := range []string{"github:", "gitlab:", "cargo:", "npm:", "pipx:", "ubi:", "aqua:", "go:", "asdf:", "vfox:"} {
		if strings.HasPrefix(k, pref) {
			k = strings.TrimPrefix(k, pref)
			break
		}
	}
	if idx := strings.LastIndexByte(k, '/'); idx >= 0 {
		tail := k[idx+1:]
		if tail == "cli" && idx > 0 {
			prev := k[:idx]
			if p := strings.LastIndexByte(prev, '/'); p >= 0 {
				prev = prev[p+1:]
			}
			prev = strings.TrimPrefix(prev, "@")
			if prev != "" {
				return prev
			}
		}
		k = tail
	}
	return strings.TrimSpace(k)
}

// ---------------------------------------------------------------------------
// 1-level polyglot monorepo language fallback (runs only when root has 0 langs)
// ---------------------------------------------------------------------------

func probeSubdirLanguages(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if _, skip := ignoreDirs[name]; skip {
			continue
		}
		if !isDirEntryDir(dir, e) {
			continue
		}
		dirs = append(dirs, name)
	}
	sort.Strings(dirs)
	if len(dirs) > 40 {
		dirs = dirs[:40]
	}

	var goDirs, rustDirs, nodeDirs, pyDirs, jvmDirs, cppDirs, rubyDirs, elixirDirs, phpDirs, swiftDirs []string
	hasFile := func(sub, file string) bool {
		st, err := os.Stat(filepath.Join(dir, sub, file))
		return err == nil && !st.IsDir()
	}
	for _, sub := range dirs {
		label := sanitizeRepoText(sub, 48)
		if label == "" {
			continue
		}
		label += "/"
		if hasFile(sub, "go.mod") {
			goDirs = append(goDirs, label)
		}
		if hasFile(sub, "Cargo.toml") {
			rustDirs = append(rustDirs, label)
		}
		if hasFile(sub, "package.json") {
			nodeDirs = append(nodeDirs, label)
		}
		if hasFile(sub, "pyproject.toml") {
			pyDirs = append(pyDirs, label)
		}
		if hasFile(sub, "pom.xml") || hasFile(sub, "build.gradle.kts") || hasFile(sub, "build.gradle") {
			jvmDirs = append(jvmDirs, label)
		}
		if hasFile(sub, "CMakeLists.txt") || hasFile(sub, "meson.build") {
			cppDirs = append(cppDirs, label)
		}
		if hasFile(sub, "Gemfile") {
			rubyDirs = append(rubyDirs, label)
		}
		if hasFile(sub, "mix.exs") {
			elixirDirs = append(elixirDirs, label)
		}
		if hasFile(sub, "composer.json") {
			phpDirs = append(phpDirs, label)
		}
		if hasFile(sub, "Package.swift") {
			swiftDirs = append(swiftDirs, label)
		}
	}

	var lines []string
	appendLang := func(lang string, subs []string) {
		if len(subs) == 0 || len(lines) >= 3 {
			return
		}
		extra := ""
		if len(subs) > 3 {
			extra = fmt.Sprintf(", +%d", len(subs)-3)
			subs = subs[:3]
		}
		lines = append(lines, fmt.Sprintf("%s: subdirs [%s%s]", lang, strings.Join(subs, ", "), extra))
	}
	appendLang("go", goDirs)
	appendLang("rust", rustDirs)
	appendLang("node", nodeDirs)
	appendLang("python", pyDirs)
	appendLang("jvm", jvmDirs)
	appendLang("cpp", cppDirs)
	appendLang("ruby", rubyDirs)
	appendLang("elixir", elixirDirs)
	appendLang("php", phpDirs)
	appendLang("swift", swiftDirs)
	return lines
}
