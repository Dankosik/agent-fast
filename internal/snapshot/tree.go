package snapshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Dankosik/agent-fast/internal/budget"
)

var ignoreDirs = map[string]struct{}{
	".git":                 {},
	".hg":                  {},
	".svn":                 {},
	".jj":                  {},
	"node_modules":         {},
	"vendor":               {},
	"dist":                 {},
	"dist-mcp":             {},
	"dist-mcp-build":       {},
	"build":                {},
	"out":                  {},
	"target":               {},
	".next":                {},
	".nuxt":                {},
	".svelte-kit":          {},
	".turbo":               {},
	".cache":               {},
	".parcel-cache":        {},
	".pytest_cache":        {},
	".mypy_cache":          {},
	".ruff_cache":          {},
	".eslintcache":         {},
	"__pycache__":          {},
	".venv":                {},
	"venv":                 {},
	".tox":                 {},
	".idea":                {},
	".vscode":              {},
	".codegraph":           {},
	".codegraph-wsl":       {},
	".artifacts":           {},
	".sqlx":                {},
	".tmp":                 {},
	".codex-runtime-proof": {},
	".mise":                {},
	".husky":               {},
	".mimocode":            {},
	".source":              {},
	".worktrees":           {},
	".direnv":              {},
	"coverage":             {},
	".terraform":           {},
	".gradle":              {},
	"Pods":                 {},
}

var ignoredRootFiles = map[string]struct{}{
	".DS_Store":        {},
	".git":             {},
	".eslintcache":     {},
	".env":             {},
	".env.local":       {},
	".env.development": {},
	".env.production":  {},
	".env.test":        {},

	// Machine-generated lockfiles (package managers are already surfaced in meta).
	"Cargo.lock":        {},
	"go.sum":            {},
	"package-lock.json": {},
	"pnpm-lock.yaml":    {},
	"yarn.lock":         {},
	"bun.lock":          {},
	"bun.lockb":         {},
	"uv.lock":           {},
	"poetry.lock":       {},
	"Pipfile.lock":      {},
	"pdm.lock":          {},
	"flake.lock":        {},
	"Gemfile.lock":      {},
	"composer.lock":     {},

	// Universal legal, community, and ignore boilerplate with near-zero startup orientation signal.
	"LICENSE":            {},
	"LICENSE.md":         {},
	"LICENSE.txt":        {},
	"LICENSE-MIT":        {},
	"LICENSE-APACHE":     {},
	"COPYING":            {},
	"NOTICE":             {},
	"CHANGELOG.md":       {},
	"CHANGES.md":         {},
	"HISTORY.md":         {},
	"CONTRIBUTING.md":    {},
	"CODE_OF_CONDUCT.md": {},
	"SECURITY.md":        {},
	"AUTHORS":            {},
	"AUTHORS.md":         {},
	"MAINTAINERS.md":     {},
	"SUPPORT.md":         {},
	".gitignore":         {},
	".gitattributes":     {},
	".gitmodules":        {},
	".editorconfig":      {},
	".dockerignore":      {},
	".npmignore":         {},
	".prettierignore":    {},
	".eslintignore":      {},
}

func isIgnoredRootFile(name string) bool {
	if _, ok := ignoredRootFiles[name]; ok {
		return true
	}
	if strings.HasSuffix(name, ".tsbuildinfo") {
		return true
	}
	if strings.HasPrefix(name, "..") && (strings.HasSuffix(name, ".bundle") || strings.HasSuffix(name, ".patch")) {
		return true
	}
	return false
}

func compareNamesNonDotFirst(a, b string) bool {
	aDot := strings.HasPrefix(a, ".")
	bDot := strings.HasPrefix(b, ".")
	if aDot != bDot {
		return !aDot
	}
	return a < b
}

func compareDotDirPriority(a, b string) bool {
	rank := func(name string) int {
		switch name {
		case ".github":
			return 0
		case ".agents":
			return 1
		default:
			return 2
		}
	}
	ra, rb := rank(a), rank(b)
	if ra != rb {
		return ra < rb
	}
	return a < b
}

func isDirEntryDir(parentDir string, e os.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&os.ModeSymlink != 0 {
		if st, err := os.Stat(filepath.Join(parentDir, e.Name())); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Directory tree probing & budget-aware formatting
// ---------------------------------------------------------------------------

type treeDirEntry struct {
	name     string
	children []string
	extra    int
}

type treeInfo struct {
	dirs        []treeDirEntry
	dotDirs     []string // collapsed dotdirs summary when >2 dotdirs alongside regular dirs
	omittedDirs int
	files       []string
	timedOut    bool
}

func probeTree(ctx context.Context, dir string, compact bool) treeInfo {
	var info treeInfo
	entries, err := os.ReadDir(dir)
	if err != nil {
		return info
	}

	// Filter ignored dirs, noisy/sensitive root files, and docs already surfaced in docs:/preloaded.
	var regularDirs []string
	var dotDirs []string
	var filteredFiles []string
	for _, e := range entries {
		name := e.Name()
		if isDirEntryDir(dir, e) {
			if _, skip := ignoreDirs[name]; skip {
				continue
			}
			if strings.HasPrefix(name, ".") {
				dotDirs = append(dotDirs, name)
			} else {
				regularDirs = append(regularDirs, name)
			}
			continue
		}
		if isIgnoredRootFile(name) {
			continue
		}
		if name == "README.md" || name == "AGENTS.md" || name == "CLAUDE.md" || name == "GEMINI.md" {
			continue
		}
		if safe := sanitizeRepoText(name, 80); safe != "" {
			filteredFiles = append(filteredFiles, safe)
		}
	}

	sort.Strings(regularDirs)
	sort.Slice(dotDirs, func(i, j int) bool {
		return compareDotDirPriority(dotDirs[i], dotDirs[j])
	})
	sort.Slice(filteredFiles, func(i, j int) bool {
		return compareNamesNonDotFirst(filteredFiles[i], filteredFiles[j])
	})
	info.files = filteredFiles

	if compact {
		// Compact mode: 1-level tree only (0 subdirectory ReadDir calls), non-dot first.
		for _, name := range regularDirs {
			if safe := sanitizeRepoText(name, 64); safe != "" {
				info.dirs = append(info.dirs, treeDirEntry{name: safe})
			}
		}
		for _, name := range dotDirs {
			if safe := sanitizeRepoText(name, 64); safe != "" {
				info.dirs = append(info.dirs, treeDirEntry{name: safe})
			}
		}
		return info
	}

	const maxTopDirs = 24
	const maxChildren = 8

	// When a repo has >2 dotdirs alongside real code dirs, collapse dotdirs into a
	// compact trailing summary so code directories never get pushed into "+N more dirs".
	var dirsToProbe []string
	if len(dotDirs) > 2 && len(regularDirs) > 0 {
		dirsToProbe = regularDirs
		info.dotDirs = make([]string, 0, len(dotDirs))
		for _, d := range dotDirs {
			if safe := sanitizeRepoText(d, 64); safe != "" {
				info.dotDirs = append(info.dotDirs, safe+"/")
			}
		}
	} else {
		dirsToProbe = make([]string, 0, len(regularDirs)+len(dotDirs))
		dirsToProbe = append(dirsToProbe, regularDirs...)
		dirsToProbe = append(dirsToProbe, dotDirs...)
	}

	probeLimit := min(maxTopDirs, len(dirsToProbe))
	info.omittedDirs = len(dirsToProbe) - probeLimit

	for i := 0; i < probeLimit; i++ {
		if ctx.Err() != nil {
			info.timedOut = true
			info.omittedDirs += probeLimit - i
			break
		}
		rawName := dirsToProbe[i]
		safeName := sanitizeRepoText(rawName, 64)
		if safeName == "" {
			continue
		}
		td := treeDirEntry{name: safeName}
		childRoot := filepath.Join(dir, rawName)

		children, err := os.ReadDir(childRoot)
		if err == nil && len(children) > 0 {
			type childItem struct {
				name  string
				isDir bool
			}
			items := make([]childItem, 0, len(children))
			for _, c := range children {
				cn := c.Name()
				cDir := isDirEntryDir(childRoot, c)
				if cDir {
					if _, skip := ignoreDirs[cn]; skip {
						continue
					}
				} else if isIgnoredRootFile(cn) {
					continue
				}
				items = append(items, childItem{name: cn, isDir: cDir})
			}
			sort.Slice(items, func(a, b int) bool {
				if items[a].isDir != items[b].isDir {
					return items[a].isDir
				}
				return compareNamesNonDotFirst(items[a].name, items[b].name)
			})
			for _, it := range items {
				label := sanitizeRepoText(it.name, 64)
				if label == "" {
					continue
				}
				if it.isDir {
					label += "/"
				}
				if len(td.children) < maxChildren {
					td.children = append(td.children, label)
				} else {
					td.extra++
				}
			}
		}
		info.dirs = append(info.dirs, td)
	}

	return info
}

func formatTree(info treeInfo, capBytes int, compact bool) string {
	if len(info.dirs) == 0 && len(info.files) == 0 && len(info.dotDirs) == 0 && !info.timedOut {
		return ""
	}
	if capBytes < len("tree:\n  a") {
		return ""
	}

	lines := []string{"tree:"}
	used := len("tree:")

	if compact {
		dirNames := make([]string, len(info.dirs))
		for i, d := range info.dirs {
			dirNames[i] = d.name + "/"
		}
		avail := capBytes - used - 1
		if len(dirNames) > 0 && avail >= 8 {
			filesReserve := 0
			if len(info.files) > 0 {
				idealFiles := formatCompactCSVLine("  ", info.files, 12, avail)
				if idealFiles != "" {
					filesReserve = min(len(idealFiles)+1, max(32, avail/2))
				}
			}
			dirBudget := avail - filesReserve
			if dirBudget < 16 {
				dirBudget = avail
			}
			if dl := formatCompactCSVLine("  ", dirNames, 14, dirBudget); dl != "" {
				lines = append(lines, dl)
				used += 1 + len(dl)
			}
		}
		if len(info.files) > 0 {
			if rem := capBytes - used - 1; rem >= 8 {
				if fl := formatCompactCSVLine("  ", info.files, 12, rem); fl != "" {
					lines = append(lines, fl)
					used += 1 + len(fl)
				}
			}
		}
		if len(lines) == 1 {
			return ""
		}
		return strings.Join(lines, "\n")
	}

	// Full mode: 2-level directories + 1 compact root files line + optional dotdirs summary.
	const maxRootFiles = 20
	avail := capBytes - used

	dotReserve := 0
	if len(info.dotDirs) > 0 && avail >= 96 {
		dotReserve = min(56, avail/8)
	}

	filesReserve := 0
	if len(info.files) > 0 {
		idealFiles := formatCompactCSVLine("  ", info.files, maxRootFiles, avail-dotReserve)
		if idealFiles != "" {
			filesReserve = min(len(idealFiles)+1, max(96, avail/4))
			if filesReserve > avail/2 && len(info.dirs) > 0 {
				filesReserve = avail / 2
			}
		}
	}

	dirLimit := capBytes - filesReserve - dotReserve
	shownDirs := 0
	for i, d := range info.dirs {
		remAfter := (len(info.dirs) - (i + 1)) + info.omittedDirs
		moreReserve := 0
		if remAfter > 0 {
			moreReserve = 1 + len(fmt.Sprintf("  ... (+%d more dirs)", remAfter))
		}
		lineAvail := dirLimit - used - 1 - moreReserve
		if lineAvail < len("  "+d.name+"/") {
			break
		}
		perDirCap := lineAvail
		if len(info.dirs) > 4 {
			// Cap single-directory line width and reserve room for remaining peer
			// directories so verbose dirs (decisions/, migrations/, plans/, scripts/)
			// never crowd out later source directories (src/, services/, tools/).
			const maxDirLine = 104
			if perDirCap > maxDirLine {
				perDirCap = maxDirLine
			}
			remPeers := min(len(info.dirs)-i-1, 10)
			if remPeers > 0 {
				peerReserve := remPeers * 14
				if fair := lineAvail - peerReserve; fair >= len("  "+d.name+"/") && fair < perDirCap {
					perDirCap = fair
				}
			}
		}
		dl := formatDirEntryLine(d, perDirCap)
		if dl == "" {
			break
		}
		lines = append(lines, dl)
		used += 1 + len(dl)
		shownDirs++
	}

	if omitted := (len(info.dirs) - shownDirs) + info.omittedDirs; omitted > 0 {
		moreLine := fmt.Sprintf("  ... (+%d more dirs)", omitted)
		if used+1+len(moreLine) <= dirLimit {
			lines = append(lines, moreLine)
			used += 1 + len(moreLine)
		}
	}
	if info.timedOut {
		toLine := "  ... [scan timeout]"
		if used+1+len(toLine) <= dirLimit {
			lines = append(lines, toLine)
			used += 1 + len(toLine)
		}
	}

	if len(info.files) > 0 {
		filesLimit := capBytes - used - 1 - dotReserve
		if filesLimit < 16 {
			filesLimit = capBytes - used - 1
		}
		if filesLimit >= 8 {
			if fl := formatCompactCSVLine("  ", info.files, maxRootFiles, filesLimit); fl != "" {
				lines = append(lines, fl)
				used += 1 + len(fl)
			}
		}
	}

	if len(info.dotDirs) > 0 {
		if dotAvail := capBytes - used - 1; dotAvail >= 16 {
			if dl := formatDotDirsSummary(info.dotDirs, dotAvail); dl != "" {
				lines = append(lines, dl)
			}
		}
	}

	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
}

func formatDotDirsSummary(dotDirs []string, maxBytes int) string {
	const prefix = "  dotdirs: "
	if len(dotDirs) == 0 || maxBytes <= len(prefix)+4 {
		return ""
	}
	limit := min(4, len(dotDirs))
	var b strings.Builder
	b.WriteString(prefix)
	shown := 0
	for i := 0; i < limit; i++ {
		it := dotDirs[i]
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		rem := len(dotDirs) - (i + 1)
		suffix := ""
		if rem > 0 {
			suffix = fmt.Sprintf(", +%d", rem)
		}
		if b.Len()+len(sep)+len(it)+len(suffix) > maxBytes {
			break
		}
		b.WriteString(sep)
		b.WriteString(it)
		shown++
	}
	if shown == 0 {
		return ""
	}
	if extra := len(dotDirs) - shown; extra > 0 {
		b.WriteString(fmt.Sprintf(", +%d", extra))
	}
	return b.String()
}

func formatDirEntryLine(d treeDirEntry, maxBytes int) string {
	base := "  " + d.name + "/"
	if len(base) > maxBytes {
		return ""
	}
	if len(d.children) == 0 {
		return base
	}

	var full string
	if d.extra > 0 {
		full = fmt.Sprintf("%s [%s, +%d]", base, strings.Join(d.children, ", "), d.extra)
	} else {
		full = fmt.Sprintf("%s [%s]", base, strings.Join(d.children, ", "))
	}
	if len(full) <= maxBytes {
		return full
	}

	// Fit as many children as possible inside maxBytes.
	var b strings.Builder
	b.WriteString(base)
	b.WriteString(" [")
	shown := 0
	totalChildren := len(d.children) + d.extra
	for i, ch := range d.children {
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		rem := totalChildren - (i + 1)
		suffix := "]"
		if rem > 0 {
			suffix = fmt.Sprintf(", +%d]", rem)
		}
		if b.Len()+len(sep)+len(ch)+len(suffix) > maxBytes {
			break
		}
		b.WriteString(sep)
		b.WriteString(ch)
		shown++
	}
	if shown == 0 {
		return base
	}
	if rem := totalChildren - shown; rem > 0 {
		b.WriteString(fmt.Sprintf(", +%d]", rem))
	} else {
		b.WriteByte(']')
	}
	return b.String()
}

func formatCompactCSVLine(prefix string, items []string, maxItems int, maxBytes int) string {
	if len(items) == 0 || maxBytes <= len(prefix)+2 {
		return ""
	}
	total := len(items)
	limit := min(maxItems, total)

	var b strings.Builder
	b.WriteString(prefix)
	shown := 0
	for i := 0; i < limit; i++ {
		it := items[i]
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		remAfter := total - (i + 1)
		suffix := ""
		if remAfter > 0 {
			suffix = fmt.Sprintf(", +%d more", remAfter)
		}
		if b.Len()+len(sep)+len(it)+len(suffix) > maxBytes {
			break
		}
		b.WriteString(sep)
		b.WriteString(it)
		shown++
	}
	if shown == 0 {
		avail := maxBytes - len(prefix)
		if avail >= 6 {
			return prefix + budget.SliceUTF8Bytes(items[0], avail-3) + "..."
		}
		return ""
	}
	if extra := total - shown; extra > 0 {
		suffix := fmt.Sprintf(", +%d more", extra)
		if b.Len()+len(suffix) <= maxBytes {
			b.WriteString(suffix)
		}
	}
	return b.String()
}

func countDirItems(searchDirs []string, relParts ...string) int {
	for _, base := range searchDirs {
		p := filepath.Join(append([]string{base}, relParts...)...)
		entries, err := os.ReadDir(p)
		if err != nil {
			continue
		}
		n := 0
		for _, e := range entries {
			name := e.Name()
			if name == ".DS_Store" || name == ".git" {
				continue
			}
			if isDirEntryDir(p, e) {
				if _, skip := ignoreDirs[name]; skip {
					continue
				}
			}
			n++
		}
		if n > 0 {
			return n
		}
	}
	return 0
}

// dedupeTreeWithMeta removes root manifests, tool configs, single-purpose CI/skills
// dotdirs, and doc directories from tree: whenever they were already emitted in
// metaDocs. Doc directories are preserved if removing them would leave tree:
// with no non-doc content (e.g., pure documentation repositories).
func dedupeTreeWithMeta(info treeInfo, metaDocs string) treeInfo {
	if metaDocs == "" {
		return info
	}

	omitFiles := make(map[string]struct{})
	omitDocDirs := make(map[string]struct{})
	hasCI := false
	hasAgentSkills := false
	hasClaudePlans := false
	hasDevcontainer := false

	for _, line := range strings.Split(metaDocs, "\n") {
		switch {
		case strings.HasPrefix(line, "go: ") && !strings.HasPrefix(line, "go: subdirs ["):
			omitFiles["go.mod"] = struct{}{}
		case strings.HasPrefix(line, "rust: ") && !strings.HasPrefix(line, "rust: subdirs ["):
			omitFiles["Cargo.toml"] = struct{}{}
		case strings.HasPrefix(line, "node: ") && !strings.HasPrefix(line, "node: subdirs ["):
			omitFiles["package.json"] = struct{}{}
			if strings.Contains(line, "(workspace)") {
				omitFiles["pnpm-workspace.yaml"] = struct{}{}
			}
		case strings.HasPrefix(line, "python: ") && !strings.HasPrefix(line, "python: subdirs ["):
			omitFiles["pyproject.toml"] = struct{}{}
		case strings.HasPrefix(line, "jvm: ") && !strings.HasPrefix(line, "jvm: subdirs ["):
			omitFiles["pom.xml"] = struct{}{}
			omitFiles["build.gradle"] = struct{}{}
			omitFiles["build.gradle.kts"] = struct{}{}
		case strings.HasPrefix(line, "cpp: ") && !strings.HasPrefix(line, "cpp: subdirs ["):
			omitFiles["CMakeLists.txt"] = struct{}{}
			omitFiles["meson.build"] = struct{}{}
		case strings.HasPrefix(line, "bazel: "):
			omitFiles["MODULE.bazel"] = struct{}{}
			omitFiles["WORKSPACE.bazel"] = struct{}{}
			omitFiles["WORKSPACE"] = struct{}{}
		case strings.HasPrefix(line, "ruby: ") && !strings.HasPrefix(line, "ruby: subdirs ["):
			omitFiles["Gemfile"] = struct{}{}
		case strings.HasPrefix(line, "elixir: ") && !strings.HasPrefix(line, "elixir: subdirs ["):
			omitFiles["mix.exs"] = struct{}{}
		case strings.HasPrefix(line, "php: ") && !strings.HasPrefix(line, "php: subdirs ["):
			omitFiles["composer.json"] = struct{}{}
		case strings.HasPrefix(line, "swift: ") && !strings.HasPrefix(line, "swift: subdirs ["):
			omitFiles["Package.swift"] = struct{}{}
		case strings.HasPrefix(line, "tools: "):
			val := strings.TrimPrefix(line, "tools: ")
			for _, tok := range splitTopLevelCSV(val) {
				switch toolItemHead(tok) {
				case "go.work":
					omitFiles["go.work"] = struct{}{}
				case "mise.toml":
					omitFiles["mise.toml"] = struct{}{}
				case ".mise.toml":
					omitFiles[".mise.toml"] = struct{}{}
				case "justfile":
					omitFiles["justfile"] = struct{}{}
					omitFiles["Justfile"] = struct{}{}
					omitFiles[".justfile"] = struct{}{}
				case "Taskfile.yml":
					omitFiles["Taskfile.yml"] = struct{}{}
				case "Taskfile.yaml":
					omitFiles["Taskfile.yaml"] = struct{}{}
				case "Makefile":
					omitFiles["Makefile"] = struct{}{}
				case "turbo":
					omitFiles["turbo.json"] = struct{}{}
				case "nx":
					omitFiles["nx.json"] = struct{}{}
				case "lefthook":
					omitFiles["lefthook.yml"] = struct{}{}
					omitFiles[".lefthook.yml"] = struct{}{}
				case "pre-commit":
					omitFiles[".pre-commit-config.yaml"] = struct{}{}
				case "flake.nix":
					omitFiles["flake.nix"] = struct{}{}
				case "devbox":
					omitFiles["devbox.json"] = struct{}{}
				case "direnv":
					omitFiles[".envrc"] = struct{}{}
				case "compose":
					omitFiles["compose.yaml"] = struct{}{}
					omitFiles["compose.yml"] = struct{}{}
					omitFiles["docker-compose.yml"] = struct{}{}
					omitFiles["docker-compose.yaml"] = struct{}{}
				case "devcontainer":
					hasDevcontainer = true
				case "ci":
					hasCI = true
				}
			}
		case strings.HasPrefix(line, "docs: "):
			val := strings.TrimPrefix(line, "docs: ")
			for _, tok := range splitTopLevelCSV(val) {
				switch toolItemHead(tok) {
				case "HANDOFF.md":
					omitFiles["HANDOFF.md"] = struct{}{}
				case "claude-progress.txt":
					omitFiles["claude-progress.txt"] = struct{}{}
				case "PROGRESS.md":
					omitFiles["PROGRESS.md"] = struct{}{}
				case "docs/":
					omitDocDirs["docs"] = struct{}{}
				case "decisions/":
					omitDocDirs["decisions"] = struct{}{}
				case "plans/":
					omitDocDirs["plans"] = struct{}{}
				case "specs/":
					omitDocDirs["specs"] = struct{}{}
				case "openspec/":
					omitDocDirs["openspec"] = struct{}{}
				case ".planning/":
					omitDocDirs[".planning"] = struct{}{}
				case ".specify/":
					omitDocDirs[".specify"] = struct{}{}
				case ".beads/":
					omitDocDirs[".beads"] = struct{}{}
				case ".claude/plans/":
					hasClaudePlans = true
				case ".agents/skills/":
					hasAgentSkills = true
				}
			}
		}
	}

	out := info
	if len(omitFiles) > 0 && len(info.files) > 0 {
		filtered := make([]string, 0, len(info.files))
		for _, f := range info.files {
			if _, drop := omitFiles[f]; !drop {
				filtered = append(filtered, f)
			}
		}
		out.files = filtered
	}

	if len(info.dirs) > 0 && (hasCI || hasAgentSkills || hasClaudePlans || hasDevcontainer || len(omitDocDirs) > 0) {
		nonDocDirs := make([]treeDirEntry, 0, len(info.dirs))
		docDirs := make([]treeDirEntry, 0, len(omitDocDirs))
		for _, d := range info.dirs {
			if hasCI && d.name == ".github" && isSingleChildDir(d, "workflows/") {
				continue
			}
			if hasAgentSkills && d.name == ".agents" && isSingleChildDir(d, "skills/") {
				continue
			}
			if hasClaudePlans && d.name == ".claude" && isSingleChildDir(d, "plans/") {
				continue
			}
			if hasDevcontainer && d.name == ".devcontainer" && isSingleChildDir(d, "devcontainer.json") {
				continue
			}
			if _, isDoc := omitDocDirs[d.name]; isDoc {
				docDirs = append(docDirs, d)
				continue
			}
			nonDocDirs = append(nonDocDirs, d)
		}
		if len(nonDocDirs) > 0 || len(out.files) > 0 || info.omittedDirs > 0 {
			out.dirs = nonDocDirs
		} else {
			out.dirs = docDirs
		}
	}

	if len(info.dotDirs) > 0 && len(omitDocDirs) > 0 {
		filteredDots := make([]string, 0, len(info.dotDirs))
		for _, dd := range info.dotDirs {
			raw := strings.TrimSuffix(dd, "/")
			if _, drop := omitDocDirs[raw]; drop {
				continue
			}
			filteredDots = append(filteredDots, dd)
		}
		out.dotDirs = filteredDots
	}

	return out
}

func isSingleChildDir(d treeDirEntry, onlyChild string) bool {
	return d.extra == 0 && len(d.children) == 1 && d.children[0] == onlyChild
}

func splitTopLevelCSV(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[':
			depth++
		case ')', ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if tok := strings.TrimSpace(s[start:i]); tok != "" {
					parts = append(parts, tok)
				}
				start = i + 1
			}
		}
	}
	if tok := strings.TrimSpace(s[start:]); tok != "" {
		parts = append(parts, tok)
	}
	return parts
}

func toolItemHead(tok string) string {
	tok = strings.TrimSpace(tok)
	if idx := strings.IndexAny(tok, " (["); idx >= 0 {
		tok = tok[:idx]
	}
	tok = strings.TrimSuffix(tok, "...")
	return strings.TrimSpace(tok)
}
