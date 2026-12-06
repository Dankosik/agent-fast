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
				mod = sanitizeRepoText(strings.TrimPrefix(line, "module "), 80)
			} else if strings.HasPrefix(line, "go ") && goVer == "" {
				goVer = sanitizeVersionSpec(strings.TrimPrefix(line, "go "), 16)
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

	// 2. Rust (Cargo.toml: workspace members/edition or single-crate name/edition/rust-version)
	if raw, _, err := readFirstSmallFile(searchDirs, "Cargo.toml", 65536); err == nil {
		if rustLine := formatCargoMeta(parseCargoToml(string(raw))); rustLine != "" {
			res.langLines = append(res.langLines, rustLine)
		}
	}

	// 3. Node (package.json + lockfile/packageManager + workspace)
	if nodeLine := probeNodeMeta(searchDirs); nodeLine != "" {
		res.langLines = append(res.langLines, nodeLine)
	}

	// 4. Python (pyproject.toml + lockfile/tool PM + requires-python + .venv/tools)
	if pyLine := probePythonMeta(searchDirs); pyLine != "" {
		res.langLines = append(res.langLines, pyLine)
	}

	// 4a. Additional major ecosystems (0 spawns, emitted only when present).
	res.langLines = append(res.langLines, probeExtraLanguages(searchDirs)...)

	// 4b. 1-level polyglot monorepo fallback when root has no language manifests.
	if len(res.langLines) == 0 {
		res.langLines = probeSubdirLanguages(dir)
		if len(res.langLines) == 0 && gitRoot != "" && !samePath(dir, gitRoot) {
			res.langLines = probeSubdirLanguages(gitRoot)
		}
	}

	// 5. Tools (go.work, mise.toml, justfile, Taskfile.yml, Makefile targets, CI workflows)
	res.toolsLine = probeToolsMeta(searchDirs)

	// 6. 1-line docs pointer
	res.docsLine = probeDocsMeta(searchDirs, agent)

	return res
}

type cargoTomlMeta struct {
	isWorkspace   bool
	members       []string
	pkgName       string
	edition       string
	rustVersion   string
	wsEdition     string
	wsRustVersion string
}

func parseCargoWorkspaceMembers(text string) (isWorkspace bool, members []string) {
	m := parseCargoToml(text)
	return m.isWorkspace, m.members
}

func parseCargoToml(text string) cargoTomlMeta {
	sc := bufio.NewScanner(strings.NewReader(text))
	var res cargoTomlMeta
	section := ""
	collectingMembers := false
	tripleQuote := ""
	var buf strings.Builder

	for sc.Scan() {
		rawLine := sc.Text()
		if tripleQuote != "" {
			tripleQuote = updateTripleQuoteState(rawLine, tripleQuote, false)
			continue
		}
		line := stripTOMLComment(rawLine)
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
			section = sec
			if sec == "workspace" || strings.HasPrefix(sec, "workspace.") {
				res.isWorkspace = true
			}
			continue
		}

		nextTriple := updateTripleQuoteState(rawLine, "", false)

		if section == "workspace" && strings.HasPrefix(trimmed, "members") {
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
		} else if section == "package" || section == "workspace.package" {
			if eq := indexUnquotedChar(trimmed, '='); eq > 0 {
				key := strings.TrimSpace(trimmed[:eq])
				val := parseTOMLStringValue(strings.TrimSpace(trimmed[eq+1:]))
				if val != "" {
					switch section {
					case "package":
						switch key {
						case "name":
							if res.pkgName == "" {
								res.pkgName = sanitizeRepoText(val, 48)
							}
						case "edition":
							if res.edition == "" {
								res.edition = sanitizeVersionSpec(val, 16)
							}
						case "rust-version":
							if res.rustVersion == "" {
								res.rustVersion = sanitizeVersionSpec(val, 16)
							}
						}
					case "workspace.package":
						switch key {
						case "edition":
							if res.wsEdition == "" {
								res.wsEdition = sanitizeVersionSpec(val, 16)
							}
						case "rust-version":
							if res.wsRustVersion == "" {
								res.wsRustVersion = sanitizeVersionSpec(val, 16)
							}
						}
					}
				}
			}
		}

		if nextTriple != "" {
			tripleQuote = nextTriple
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
				if clean := sanitizeRepoText(val, 48); clean != "" {
					res.members = append(res.members, clean)
				}
			}
		}
	}
	return res
}

func formatCargoMeta(m cargoTomlMeta) string {
	formatDetails := func(edition, rustVer string) string {
		var parts []string
		if edition != "" {
			parts = append(parts, "edition "+edition)
		}
		if rustVer != "" {
			parts = append(parts, "rust "+rustVer)
		}
		return strings.Join(parts, ", ")
	}

	if m.isWorkspace {
		ed := m.wsEdition
		if ed == "" {
			ed = m.edition
		}
		rv := m.wsRustVersion
		if rv == "" {
			rv = m.rustVersion
		}
		var base string
		if len(m.members) > 0 {
			members := m.members
			extra := ""
			if len(members) > 6 {
				extra = fmt.Sprintf(", +%d", len(members)-6)
				members = members[:6]
			}
			base = fmt.Sprintf("rust: cargo workspace [%s%s]", strings.Join(members, ", "), extra)
		} else {
			base = "rust: cargo workspace"
		}
		if det := formatDetails(ed, rv); det != "" {
			return fmt.Sprintf("%s (%s)", base, det)
		}
		return base
	}

	name := m.pkgName
	if name == "" {
		name = "cargo crate"
	}
	if det := formatDetails(m.edition, m.rustVersion); det != "" {
		return fmt.Sprintf("rust: %s (%s)", name, det)
	}
	return fmt.Sprintf("rust: %s", name)
}

func parseTOMLStringValue(val string) string {
	val = strings.TrimSpace(val)
	if len(val) < 2 {
		return ""
	}
	if strings.HasPrefix(val, `"""`) || strings.HasPrefix(val, `'''`) {
		return ""
	}
	q := val[0]
	if q != '"' && q != '\'' {
		return ""
	}
	for i := 1; i < len(val); i++ {
		if q == '"' && val[i] == '\\' && i+1 < len(val) {
			i++
			continue
		}
		if val[i] == q {
			if strings.TrimSpace(val[i+1:]) != "" {
				return ""
			}
			return strings.TrimSpace(val[1:i])
		}
	}
	return ""
}

type pyprojectMeta struct {
	name           string
	requiresPython string
	toolPM         string
	devTools       []string
}

func probePythonMeta(searchDirs []string) string {
	raw, _, err := readFirstSmallFile(searchDirs, "pyproject.toml", 32768)
	if err != nil {
		return ""
	}
	meta := parsePyprojectToml(string(raw))

	pm := ""
	switch {
	case fileExistsInDirs(searchDirs, "uv.lock"):
		pm = "uv"
	case fileExistsInDirs(searchDirs, "poetry.lock"):
		pm = "poetry"
	case fileExistsInDirs(searchDirs, "pdm.lock"):
		pm = "pdm"
	case fileExistsInDirs(searchDirs, "Pipfile.lock"):
		pm = "pipenv"
	default:
		pm = meta.toolPM
	}

	var details []string
	if pm != "" {
		details = append(details, pm)
	}
	if meta.requiresPython != "" {
		details = append(details, meta.requiresPython)
	}
	if dirExistsInDirs(searchDirs, ".venv") {
		details = append(details, ".venv")
	} else if dirExistsInDirs(searchDirs, "venv") {
		details = append(details, "venv")
	}
	for i, dt := range meta.devTools {
		if i >= 2 {
			break
		}
		details = append(details, dt)
	}

	if meta.name != "" {
		if len(details) > 0 {
			return fmt.Sprintf("python: %s (%s)", meta.name, strings.Join(details, ", "))
		}
		return fmt.Sprintf("python: %s", meta.name)
	}
	if pm != "" {
		rest := details[1:]
		if len(rest) > 0 {
			return fmt.Sprintf("python: %s (%s)", pm, strings.Join(rest, ", "))
		}
		return fmt.Sprintf("python: %s", pm)
	}
	if len(details) > 0 {
		return fmt.Sprintf("python: pyproject.toml (%s)", strings.Join(details, ", "))
	}
	return "python: pyproject.toml"
}

func parsePyprojectToml(text string) pyprojectMeta {
	sc := bufio.NewScanner(strings.NewReader(text))
	var res pyprojectMeta
	section := ""
	tripleQuote := ""
	var poetryName, poetryPython string
	var hasUV, hasPoetry, hasPDM, hasHatch bool
	var hasPytest, hasRuff, hasMypy, hasPyright bool

	for sc.Scan() {
		rawLine := sc.Text()
		if tripleQuote != "" {
			tripleQuote = updateTripleQuoteState(rawLine, tripleQuote, false)
			continue
		}
		trimmed := strings.TrimSpace(stripTOMLComment(rawLine))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			sec := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			section = sec
			switch {
			case sec == "tool.uv" || strings.HasPrefix(sec, "tool.uv."):
				hasUV = true
			case sec == "tool.poetry" || strings.HasPrefix(sec, "tool.poetry."):
				hasPoetry = true
			case sec == "tool.pdm" || strings.HasPrefix(sec, "tool.pdm."):
				hasPDM = true
			case sec == "tool.hatch" || strings.HasPrefix(sec, "tool.hatch."):
				hasHatch = true
			case sec == "tool.pytest" || strings.HasPrefix(sec, "tool.pytest."):
				hasPytest = true
			case sec == "tool.ruff" || strings.HasPrefix(sec, "tool.ruff."):
				hasRuff = true
			case sec == "tool.mypy" || strings.HasPrefix(sec, "tool.mypy."):
				hasMypy = true
			case sec == "tool.pyright" || strings.HasPrefix(sec, "tool.pyright.") || sec == "tool.basedpyright" || strings.HasPrefix(sec, "tool.basedpyright."):
				hasPyright = true
			}
			continue
		}

		nextTriple := updateTripleQuoteState(rawLine, "", false)

		if eq := indexUnquotedChar(trimmed, '='); eq > 0 {
			key := strings.TrimSpace(trimmed[:eq])
			val := parseTOMLStringValue(strings.TrimSpace(trimmed[eq+1:]))
			if val != "" {
				switch section {
				case "project":
					switch key {
					case "name":
						if res.name == "" {
							res.name = sanitizeRepoText(val, 48)
						}
					case "requires-python":
						if res.requiresPython == "" {
							res.requiresPython = sanitizeVersionSpec(val, 24)
						}
					}
				case "tool.poetry":
					if key == "name" && poetryName == "" {
						poetryName = sanitizeRepoText(val, 48)
					}
				case "tool.poetry.dependencies":
					if key == "python" && poetryPython == "" {
						poetryPython = sanitizeVersionSpec(val, 24)
					}
				}
			}
		}

		if nextTriple != "" {
			tripleQuote = nextTriple
		}
	}

	switch {
	case hasUV:
		res.toolPM = "uv"
	case hasPoetry:
		res.toolPM = "poetry"
	case hasPDM:
		res.toolPM = "pdm"
	case hasHatch:
		res.toolPM = "hatch"
	}
	if res.name == "" {
		res.name = poetryName
	}
	if res.requiresPython == "" {
		res.requiresPython = poetryPython
	}
	if hasPytest {
		res.devTools = append(res.devTools, "pytest")
	}
	if hasRuff {
		res.devTools = append(res.devTools, "ruff")
	}
	if hasMypy {
		res.devTools = append(res.devTools, "mypy")
	}
	if hasPyright {
		res.devTools = append(res.devTools, "pyright")
	}
	return res
}

func probeExtraLanguages(searchDirs []string) []string {
	var out []string
	switch {
	case fileExistsInDirs(searchDirs, "pom.xml"):
		out = append(out, "jvm: maven")
	case fileExistsInDirs(searchDirs, "build.gradle.kts") || fileExistsInDirs(searchDirs, "build.gradle"):
		out = append(out, "jvm: gradle")
	}
	switch {
	case fileExistsInDirs(searchDirs, "CMakeLists.txt"):
		out = append(out, "cpp: cmake")
	case fileExistsInDirs(searchDirs, "meson.build"):
		out = append(out, "cpp: meson")
	}
	if fileExistsInDirs(searchDirs, "MODULE.bazel") || fileExistsInDirs(searchDirs, "WORKSPACE.bazel") || fileExistsInDirs(searchDirs, "WORKSPACE") {
		out = append(out, "bazel: workspace")
	}
	if fileExistsInDirs(searchDirs, "Gemfile") {
		out = append(out, "ruby: bundler")
	}
	if fileExistsInDirs(searchDirs, "mix.exs") {
		out = append(out, "elixir: mix")
	}
	if fileExistsInDirs(searchDirs, "composer.json") {
		out = append(out, "php: composer")
	}
	if fileExistsInDirs(searchDirs, "Package.swift") {
		out = append(out, "swift: spm")
	}
	return out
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
	raw, _, pkgErr := readFirstSmallFile(searchDirs, "package.json", 65536)
	pnpmWSRaw, _, pnpmWSErr := readFirstSmallFile(searchDirs, "pnpm-workspace.yaml", 16384)
	hasPnpmWS := pnpmWSErr == nil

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

	var wsPatterns []string
	if hasPnpmWS {
		wsPatterns = parsePnpmWorkspacePackages(pnpmWSRaw)
	}
	if len(wsPatterns) == 0 && len(pkg.Workspaces) > 0 {
		wsPatterns = parsePackageJSONWorkspaces(pkg.Workspaces)
	}
	isWS := hasPnpmWS || len(wsPatterns) > 0
	if !isWS {
		ws := bytes.TrimSpace(pkg.Workspaces)
		if len(ws) > 0 && !bytes.Equal(ws, []byte("null")) && !bytes.Equal(ws, []byte("[]")) && !bytes.Equal(ws, []byte("{}")) {
			isWS = true
		}
	}

	pmLabel := pm
	if isWS {
		if len(wsPatterns) > 0 {
			shown := wsPatterns
			extra := ""
			if len(shown) > 4 {
				extra = fmt.Sprintf(", +%d", len(shown)-4)
				shown = shown[:4]
			}
			pmLabel += fmt.Sprintf(" (workspace: %s%s)", strings.Join(shown, ", "), extra)
		} else {
			pmLabel += " (workspace)"
		}
	}

	if len(pkg.Scripts) > 0 {
		names := make([]string, 0, len(pkg.Scripts))
		seen := make(map[string]struct{}, len(pkg.Scripts))
		for k := range pkg.Scripts {
			clean := sanitizeRepoText(k, 40)
			if clean == "" {
				continue
			}
			if _, dup := seen[clean]; dup {
				continue
			}
			seen[clean] = struct{}{}
			names = append(names, clean)
		}
		if len(names) > 0 {
			sort.Strings(names)
			return fmt.Sprintf("node: %s | scripts: %s", pmLabel, formatLimitedNames(names, 8))
		}
	}
	return fmt.Sprintf("node: %s", pmLabel)
}

func parsePnpmWorkspacePackages(raw []byte) []string {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	inPackages := false
	var out []string
	seen := make(map[string]struct{})
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(stripYAMLInlineComment(line))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := countLeadingSpaces(line)
		if indent == 0 {
			if trimmed == "packages:" || strings.HasPrefix(trimmed, "packages:") {
				inPackages = true
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "packages:"))
				if strings.HasPrefix(rest, "[") && strings.HasSuffix(rest, "]") {
					inner := rest[1 : len(rest)-1]
					for _, part := range strings.Split(inner, ",") {
						addWorkspacePattern(&out, seen, part)
					}
					break
				}
				continue
			}
			if inPackages {
				break
			}
			continue
		}
		if !inPackages {
			continue
		}
		if strings.HasPrefix(trimmed, "-") {
			item := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			addWorkspacePattern(&out, seen, item)
		}
	}
	return out
}

func parsePackageJSONWorkspaces(raw json.RawMessage) []string {
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		var obj struct {
			Packages []string `json:"packages"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil
		}
		list = obj.Packages
	}
	var out []string
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		addWorkspacePattern(&out, seen, item)
	}
	return out
}

func addWorkspacePattern(out *[]string, seen map[string]struct{}, raw string) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`)
	s = strings.TrimPrefix(s, "./")
	if s == "" || strings.HasPrefix(s, "!") {
		return
	}
	clean := sanitizeRepoText(s, 36)
	if clean == "" {
		return
	}
	if _, dup := seen[clean]; dup {
		return
	}
	seen[clean] = struct{}{}
	*out = append(*out, clean)
}

func parseGoWorkUses(raw []byte) []string {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	inUse := false
	var out []string
	seen := make(map[string]struct{})
	addUse := func(rawTok string) {
		tok := strings.TrimSpace(rawTok)
		tok = strings.Trim(tok, `"'`+"`")
		tok = strings.TrimPrefix(tok, "./")
		if tok == "" || tok == "." {
			return
		}
		clean := sanitizeRepoText(tok, 36)
		if clean == "" {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	for sc.Scan() {
		line := sc.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if inUse {
			if trimmed == ")" {
				inUse = false
				continue
			}
			if strings.HasSuffix(trimmed, ")") {
				addUse(strings.TrimSuffix(trimmed, ")"))
				inUse = false
				continue
			}
			addUse(trimmed)
			continue
		}
		if strings.HasPrefix(trimmed, "use ") || strings.HasPrefix(trimmed, "use\t") || trimmed == "use(" {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "use"))
			if strings.HasPrefix(rest, "(") {
				inUse = true
				rest = strings.TrimSpace(strings.TrimPrefix(rest, "("))
				if strings.HasSuffix(rest, ")") {
					addUse(strings.TrimSuffix(rest, ")"))
					inUse = false
				} else if rest != "" {
					addUse(rest)
				}
				continue
			}
			addUse(rest)
		}
	}
	return out
}

func probeToolsMeta(searchDirs []string) string {
	var items []string

	if gwRaw, _, err := readFirstSmallFile(searchDirs, "go.work", 16384); err == nil {
		uses := parseGoWorkUses(gwRaw)
		if len(uses) > 0 {
			shown := uses
			extra := ""
			if len(shown) > 4 {
				extra = fmt.Sprintf(", +%d", len(shown)-4)
				shown = shown[:4]
			}
			items = append(items, fmt.Sprintf("go.work (%s%s)", strings.Join(shown, ", "), extra))
		} else {
			items = append(items, "go.work")
		}
	}

	justRaw, hasJust := readFirstOf(searchDirs, []string{"justfile", "Justfile", ".justfile"}, 98304)

	if miseRaw, miseName, ok := readFirstNamed(searchDirs, []string{"mise.toml", ".mise.toml"}, 32768); ok {
		kind, shown, extra := parseMiseToml(miseRaw, hasJust)
		switch {
		case kind == "tasks" && len(shown) > 0:
			if extra > 0 {
				items = append(items, fmt.Sprintf("%s (tasks: %s, +%d)", miseName, strings.Join(shown, ", "), extra))
			} else {
				items = append(items, fmt.Sprintf("%s (tasks: %s)", miseName, strings.Join(shown, ", ")))
			}
		case kind == "tools" && len(shown) > 0:
			if extra > 0 {
				items = append(items, fmt.Sprintf("%s (%s, +%d)", miseName, strings.Join(shown, ", "), extra))
			} else {
				items = append(items, fmt.Sprintf("%s (%s)", miseName, strings.Join(shown, ", ")))
			}
		default:
			items = append(items, miseName)
		}
	}

	if hasJust {
		recipes, extra := parseJustfileRecipes(justRaw, 6)
		if len(recipes) > 0 {
			if extra > 0 {
				items = append(items, fmt.Sprintf("justfile (%s, +%d)", strings.Join(recipes, ", "), extra))
			} else {
				items = append(items, fmt.Sprintf("justfile (%s)", strings.Join(recipes, ", ")))
			}
		} else {
			items = append(items, "justfile")
		}
	}

	if taskRaw, taskName, ok := readFirstNamed(searchDirs, []string{"Taskfile.yml", "Taskfile.yaml"}, 65536); ok {
		tasks, extra := parseTaskfileTasks(taskRaw, 6)
		if len(tasks) > 0 {
			if extra > 0 {
				items = append(items, fmt.Sprintf("%s (%s, +%d)", taskName, strings.Join(tasks, ", "), extra))
			} else {
				items = append(items, fmt.Sprintf("%s (%s)", taskName, strings.Join(tasks, ", ")))
			}
		} else {
			items = append(items, taskName)
		}
	}

	if raw, makeDir, err := readFirstSmallFile(searchDirs, "Makefile", 98304); err == nil {
		targets, extra := parseMakeTargetsWithIncludes(makeDir, raw, 8)
		if len(targets) > 0 {
			if extra > 0 {
				items = append(items, fmt.Sprintf("Makefile (%s, +%d)", strings.Join(targets, ", "), extra))
			} else {
				items = append(items, fmt.Sprintf("Makefile (%s)", strings.Join(targets, ", ")))
			}
		} else {
			items = append(items, "Makefile")
		}
	}

	if fileExistsInDirs(searchDirs, "turbo.json") {
		items = append(items, "turbo")
	}
	if fileExistsInDirs(searchDirs, "nx.json") {
		items = append(items, "nx")
	}
	if fileExistsInDirs(searchDirs, "lefthook.yml") || fileExistsInDirs(searchDirs, ".lefthook.yml") {
		items = append(items, "lefthook")
	}
	if fileExistsInDirs(searchDirs, ".pre-commit-config.yaml") {
		items = append(items, "pre-commit")
	}
	if countDirItems(searchDirs, ".husky") > 0 {
		items = append(items, "husky")
	}
	if fileExistsInDirs(searchDirs, "flake.nix") {
		items = append(items, "flake.nix")
	}
	if fileExistsInDirs(searchDirs, "devbox.json") {
		items = append(items, "devbox")
	}
	if fileExistsInDirs(searchDirs, ".envrc") {
		items = append(items, "direnv")
	}
	if fileExistsInDirs(searchDirs, "compose.yaml") || fileExistsInDirs(searchDirs, "compose.yml") ||
		fileExistsInDirs(searchDirs, "docker-compose.yml") || fileExistsInDirs(searchDirs, "docker-compose.yaml") {
		items = append(items, "compose")
	}
	if fileExistsInDirs(searchDirs, filepath.Join(".devcontainer", "devcontainer.json")) {
		items = append(items, "devcontainer")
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

func readFirstOf(searchDirs []string, names []string, maxBytes int64) ([]byte, bool) {
	raw, _, ok := readFirstNamed(searchDirs, names, maxBytes)
	return raw, ok
}

func readFirstNamed(searchDirs []string, names []string, maxBytes int64) ([]byte, string, bool) {
	for _, name := range names {
		if raw, _, err := readFirstSmallFile(searchDirs, name, maxBytes); err == nil {
			return raw, name, true
		}
	}
	return nil, "", false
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

	hasAgentsMD := fileExistsInDirs(searchDirs, "AGENTS.md")
	hasClaudeMD := fileExistsInDirs(searchDirs, "CLAUDE.md")
	hasGeminiMD := fileExistsInDirs(searchDirs, "GEMINI.md")

	if fileExistsInDirs(searchDirs, "README.md") {
		items = append(items, "README.md")
	}
	// Hide AGENTS.md on hosts that load it natively (or as fallback when GEMINI.md is absent).
	hideAgentsMD := agent == AgentAgy || agent == AgentClaude || agent == AgentCodex || agent == AgentOpenCode ||
		agent == AgentCursor || agent == AgentQwen || (agent == AgentGemini && !hasGeminiMD)
	if hasAgentsMD && !hideAgentsMD {
		items = append(items, "AGENTS.md")
	}
	// Hide CLAUDE.md on Claude Code and on OpenCode when it falls back to CLAUDE.md.
	hideClaudeMD := agent == AgentClaude || (agent == AgentOpenCode && !hasAgentsMD)
	if hasClaudeMD && !hideClaudeMD {
		items = append(items, "CLAUDE.md")
	}
	// Hide GEMINI.md on hosts that load it natively (Gemini CLI and Antigravity).
	if hasGeminiMD && agent != AgentGemini && agent != AgentAgy {
		items = append(items, "GEMINI.md")
	}
	for _, handoffFile := range []string{"HANDOFF.md", "claude-progress.txt", "PROGRESS.md"} {
		if fileExistsInDirs(searchDirs, handoffFile) {
			items = append(items, handoffFile)
		}
	}

	if n := countDirItems(searchDirs, "docs"); n > 0 {
		var subTags []string
		if countDirItems(searchDirs, "docs", "adr") > 0 {
			subTags = append(subTags, "adr/")
		}
		if countDirItems(searchDirs, "docs", "decisions") > 0 {
			subTags = append(subTags, "decisions/")
		}
		if len(subTags) > 0 {
			items = append(items, fmt.Sprintf("docs/ (%d, %s)", n, strings.Join(subTags, ", ")))
		} else {
			items = append(items, fmt.Sprintf("docs/ (%d)", n))
		}
	}
	docDirs := []struct {
		parts []string
		label string
		bare  bool
	}{
		{[]string{"decisions"}, "decisions/", false},
		{[]string{"plans"}, "plans/", false},
		{[]string{"specs"}, "specs/", false},
		{[]string{"openspec"}, "openspec/", false},
		{[]string{".planning"}, ".planning/", false},
		{[]string{".specify"}, ".specify/", false},
		{[]string{".claude", "plans"}, ".claude/plans/", false},
		{[]string{".beads"}, ".beads/", true},
		{[]string{".agents", "skills"}, ".agents/skills/", false},
	}
	for _, dd := range docDirs {
		if n := countDirItems(searchDirs, dd.parts...); n > 0 {
			if dd.bare {
				items = append(items, dd.label)
			} else {
				items = append(items, fmt.Sprintf("%s (%d)", dd.label, n))
			}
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

func dirExistsInDirs(dirs []string, name string) bool {
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return true
		}
	}
	return false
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
