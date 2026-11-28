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
		if name == "README.md" || name == "AGENTS.md" || name == "CLAUDE.md" {
			continue
		}
		filteredFiles = append(filteredFiles, name)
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
			info.dirs = append(info.dirs, treeDirEntry{name: name})
		}
		for _, name := range dotDirs {
			info.dirs = append(info.dirs, treeDirEntry{name: name})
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
		info.dotDirs = make([]string, len(dotDirs))
		for i, d := range dotDirs {
			info.dotDirs[i] = d + "/"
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
		name := dirsToProbe[i]
		td := treeDirEntry{name: name}
		childRoot := filepath.Join(dir, name)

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
				label := it.name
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
