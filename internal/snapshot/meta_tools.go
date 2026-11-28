package snapshot

import (
	"bufio"
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	makeTargetTokRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	justIdentRe     = regexp.MustCompile(`^@?([A-Za-z][A-Za-z0-9_-]*)(.*)$`)
	canonicalTask   = []string{
		"dev", "start", "run", "build", "test", "check", "verify",
		"lint", "typecheck", "fmt", "format", "vet", "clean", "migrate", "deploy",
	}
)

// prioritizeNames keeps natural order when all names fit within limit, and
// promotes canonical dev targets (dev/run/build/test/check/lint/typecheck/fmt...)
// when truncation is required.
func prioritizeNames(names []string, limit int) (shown []string, extra int) {
	if limit <= 0 || len(names) == 0 {
		return nil, len(names)
	}
	if len(names) <= limit {
		out := make([]string, len(names))
		copy(out, names)
		return out, 0
	}

	present := make(map[string]struct{}, len(names))
	for _, n := range names {
		present[n] = struct{}{}
	}

	picked := make(map[string]struct{}, limit)
	shown = make([]string, 0, limit)
	for _, canon := range canonicalTask {
		if _, ok := present[canon]; ok {
			shown = append(shown, canon)
			picked[canon] = struct{}{}
			if len(shown) >= limit {
				break
			}
		}
	}
	for _, n := range names {
		if len(shown) >= limit {
			break
		}
		if _, ok := picked[n]; ok {
			continue
		}
		shown = append(shown, n)
		picked[n] = struct{}{}
	}
	return shown, len(names) - len(shown)
}

func formatLimitedNames(names []string, limit int) string {
	shown, extra := prioritizeNames(names, limit)
	if len(shown) == 0 {
		return ""
	}
	if extra > 0 {
		return fmt.Sprintf("%s, +%d", strings.Join(shown, ", "), extra)
	}
	return strings.Join(shown, ", ")
}

// ---------------------------------------------------------------------------
// Makefile parsing (with 1-level include / -include / sinclude resolution)
// ---------------------------------------------------------------------------

func parseMakeTargets(raw []byte, maxTargets int) []string {
	all, _ := collectMakeTargets(raw)
	shown, _ := prioritizeNames(all, maxTargets)
	return shown
}

func parseMakeTargetsWithIncludes(dir string, raw []byte, maxTargets int) (shown []string, extra int) {
	seen := make(map[string]struct{})
	var all []string
	appendUnique := func(targets []string) {
		for _, t := range targets {
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			all = append(all, t)
		}
	}

	topTargets, includes := collectMakeTargets(raw)
	appendUnique(topTargets)

	if dir != "" && len(includes) > 0 {
		const maxIncludedFiles = 8
		absDir, err := filepath.Abs(dir)
		if err == nil {
			absDir = filepath.Clean(absDir)
			readCount := 0
			visited := map[string]struct{}{
				filepath.Join(absDir, "Makefile"): {},
			}
			for _, inc := range includes {
				if readCount >= maxIncludedFiles {
					break
				}
				paths := resolveMakeIncludePaths(absDir, inc)
				for _, p := range paths {
					if readCount >= maxIncludedFiles {
						break
					}
					if _, dup := visited[p]; dup {
						continue
					}
					visited[p] = struct{}{}
					incRaw, err := readSmallFile(p, 98304)
					if err != nil {
						continue
					}
					readCount++
					incTargets, _ := collectMakeTargets(incRaw)
					appendUnique(incTargets)
				}
			}
		}
	}

	return prioritizeNames(all, maxTargets)
}

func resolveMakeIncludePaths(absDir, pattern string) []string {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || strings.Contains(pattern, "$") || filepath.IsAbs(pattern) {
		return nil
	}
	var candidates []string
	full := filepath.Join(absDir, filepath.FromSlash(pattern))
	if strings.ContainsAny(pattern, "*?[") {
		matches, err := filepath.Glob(full)
		if err != nil {
			return nil
		}
		sort.Strings(matches)
		candidates = matches
	} else {
		candidates = []string{full}
	}

	evalBase := absDir
	if resolvedBase, err := filepath.EvalSymlinks(absDir); err == nil {
		evalBase = filepath.Clean(resolvedBase)
	}
	evalPrefix := evalBase + string(filepath.Separator)

	var safe []string
	prefix := absDir + string(filepath.Separator)
	for _, c := range candidates {
		clean := filepath.Clean(c)
		if !strings.HasPrefix(clean, prefix) {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			resolvedClean := filepath.Clean(resolved)
			if !strings.HasPrefix(resolvedClean, evalPrefix) {
				continue
			}
		}
		safe = append(safe, clean)
	}
	return safe
}

func collectMakeTargets(raw []byte) (targets []string, includes []string) {
	seen := make(map[string]struct{})
	inDefine := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if isMakeDefineStart(trimmed) {
			inDefine = true
			continue
		}
		if inDefine {
			if trimmed == "endef" || strings.HasPrefix(trimmed, "endef ") {
				inDefine = false
			}
			continue
		}
		if line[0] == '\t' || line[0] == ' ' {
			continue
		}
		if rest, ok := trimMakeIncludePrefix(trimmed); ok {
			if idx := strings.IndexByte(rest, '#'); idx >= 0 {
				rest = rest[:idx]
			}
			for _, f := range strings.Fields(rest) {
				includes = append(includes, f)
			}
			continue
		}
		for _, t := range extractMakeRuleTargets(line) {
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			targets = append(targets, t)
		}
	}
	return targets, includes
}

func isMakeDefineStart(trimmed string) bool {
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false
	}
	i := 0
	for i < len(fields) && (fields[i] == "override" || fields[i] == "export" || fields[i] == "private") {
		i++
	}
	return i < len(fields) && fields[i] == "define"
}

func extractMakeRuleTargets(line string) []string {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return nil
	}
	// Reject :=, ::=, :::= variable assignments while keeping double-colon rules (clean::).
	afterColon := line[colon+1:]
	for strings.HasPrefix(afterColon, ":") {
		afterColon = afterColon[1:]
	}
	if strings.HasPrefix(afterColon, "=") {
		return nil
	}
	lhs := line[:colon]
	// Reject variable assignments (FOO = a:b, FOO ?= url:tag, FOO += ...).
	if strings.ContainsRune(lhs, '=') {
		return nil
	}
	fields := strings.Fields(lhs)
	if len(fields) == 0 {
		return nil
	}
	var out []string
	for _, f := range fields {
		if strings.HasPrefix(f, ".") || strings.HasPrefix(f, "_") || !makeTargetTokRe.MatchString(f) {
			return nil
		}
		out = append(out, f)
	}
	return out
}

func trimMakeIncludePrefix(trimmed string) (string, bool) {
	for _, pref := range []string{"include ", "-include ", "sinclude ", "include\t", "-include\t", "sinclude\t"} {
		if strings.HasPrefix(trimmed, pref) {
			return strings.TrimSpace(trimmed[len(pref):]), true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// justfile recipe parser
// ---------------------------------------------------------------------------

func parseJustfileRecipes(raw []byte, maxRecipes int) (shown []string, extra int) {
	seen := make(map[string]struct{})
	var all []string
	nextPrivate := false
	tripleQuote := ""

	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		if tripleQuote != "" {
			tripleQuote = updateTripleQuoteState(line, tripleQuote, true)
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if hasJustPrivateAttr(trimmed) {
				nextPrivate = true
			}
			continue
		}
		if nextState := updateTripleQuoteState(line, "", true); nextState != "" {
			tripleQuote = nextState
			nextPrivate = false
			continue
		}
		if isJustKeywordLine(trimmed) {
			nextPrivate = false
			continue
		}
		m := justIdentRe.FindStringSubmatch(line)
		if len(m) < 3 {
			nextPrivate = false
			continue
		}
		name := m[1]
		rest := m[2]
		restTrim := strings.TrimSpace(rest)
		// Variable assignment (name := value), not a recipe.
		if strings.HasPrefix(restTrim, ":=") {
			nextPrivate = false
			continue
		}
		if !hasUnquotedSingleColon(rest) {
			nextPrivate = false
			continue
		}
		isPriv := nextPrivate || strings.HasPrefix(name, "_")
		nextPrivate = false
		if isPriv {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		all = append(all, name)
	}

	// Filter out boilerplate "default" recipe (usually just `@just --list`).
	var filtered []string
	for _, r := range all {
		if r == "default" {
			continue
		}
		filtered = append(filtered, r)
	}
	if len(filtered) == 0 {
		return nil, 0
	}
	return prioritizeNames(filtered, maxRecipes)
}

func hasJustPrivateAttr(trimmed string) bool {
	inner := trimmed[1 : len(trimmed)-1]
	inDouble, inSingle, escaped := false, false, false
	var cur strings.Builder
	flush := func() bool {
		tok := strings.TrimSpace(cur.String())
		cur.Reset()
		return tok == "private"
	}
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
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
		if inDouble || inSingle {
			continue
		}
		if ch == ',' {
			if flush() {
				return true
			}
			continue
		}
		cur.WriteByte(ch)
	}
	return flush()
}

func updateTripleQuoteState(line string, active string, allowBacktick bool) string {
	inDouble := false
	inSingle := false
	inBacktick := false
	escaped := false

	for i := 0; i < len(line); i++ {
		if active != "" {
			if active == `"""` && line[i] == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if strings.HasPrefix(line[i:], active) {
				active = ""
				i += 2
			}
			continue
		}
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		if !inDouble && !inSingle && !inBacktick {
			if ch == '#' {
				return ""
			}
			if strings.HasPrefix(line[i:], `"""`) {
				active = `"""`
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], `'''`) {
				active = `'''`
				i += 2
				continue
			}
			if allowBacktick && strings.HasPrefix(line[i:], "```") {
				active = "```"
				i += 2
				continue
			}
		}
		switch ch {
		case '"':
			if !inSingle && !inBacktick {
				inDouble = !inDouble
			}
		case '\'':
			if !inDouble && !inBacktick {
				inSingle = !inSingle
			}
		case '`':
			if allowBacktick && !inDouble && !inSingle {
				inBacktick = !inBacktick
			}
		}
	}
	return active
}

func isJustKeywordLine(trimmed string) bool {
	if trimmed == "else" {
		return true
	}
	for _, kw := range []string{"set ", "set\t", "export ", "export\t", "alias ", "alias\t", "import ", "import\t", "import?", "mod ", "mod\t", "mod?", "if ", "if\t", "else ", "else\t", "else{"} {
		if strings.HasPrefix(trimmed, kw) {
			return true
		}
	}
	return false
}

func hasUnquotedSingleColon(s string) bool {
	inDouble := false
	inSingle := false
	inBacktick := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && inDouble {
			escaped = true
			continue
		}
		switch ch {
		case '"':
			if !inSingle && !inBacktick {
				inDouble = !inDouble
			}
		case '\'':
			if !inDouble && !inBacktick {
				inSingle = !inSingle
			}
		case '`':
			if !inDouble && !inSingle {
				inBacktick = !inBacktick
			}
		case '#':
			if !inDouble && !inSingle && !inBacktick {
				return false
			}
		case ':':
			if !inDouble && !inSingle && !inBacktick {
				if i+1 < len(s) && (s[i+1] == '=' || s[i+1] == ':') {
					return false
				}
				return true
			}
		}
	}
	return false
}
