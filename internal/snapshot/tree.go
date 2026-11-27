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
	".git":           {},
	".hg":            {},
	".svn":           {},
	"node_modules":   {},
	"vendor":         {},
	"dist":           {},
	"build":          {},
	"out":            {},
	"target":         {},
	".next":          {},
	".nuxt":          {},
	".svelte-kit":    {},
	".turbo":         {},
	".cache":         {},
	".pytest_cache":  {},
	".mypy_cache":    {},
	".ruff_cache":    {},
	"__pycache__":    {},
	".venv":          {},
	"venv":           {},
	".tox":           {},
	".idea":          {},
	".vscode":        {},
	".codegraph":     {},
	".codegraph-wsl": {},
	"coverage":       {},
	".terraform":     {},
	".gradle":        {},
	"Pods":           {},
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
	omittedDirs int
	files       []string
	timedOut    bool
}

func probeTree(ctx context.Context, dir string, agent AgentFormat, compact bool) treeInfo {
	var info treeInfo
	entries, err := os.ReadDir(dir)
	if err != nil {
		return info
	}

	// Filter ignored dirs, .DS_Store, and preloaded Claude files BEFORE counting/slicing.
	var filteredDirs []os.DirEntry
	var filteredFiles []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			if _, skip := ignoreDirs[name]; skip {
				continue
			}
			filteredDirs = append(filteredDirs, e)
			continue
		}
		if name == ".DS_Store" || name == ".git" {
			continue
		}
		if agent == AgentClaude && (name == "CLAUDE.md" || name == "AGENTS.md") {
			continue
		}
		filteredFiles = append(filteredFiles, name)
	}

	sort.Slice(filteredDirs, func(i, j int) bool {
		return filteredDirs[i].Name() < filteredDirs[j].Name()
	})
	sort.Strings(filteredFiles)
	info.files = filteredFiles

	if compact {
		// Compact mode: 1-level tree only (0 subdirectory ReadDir calls).
		for _, d := range filteredDirs {
			info.dirs = append(info.dirs, treeDirEntry{name: d.Name()})
		}
		return info
	}

	const maxTopDirs = 24
	const maxChildren = 8

	probeLimit := min(maxTopDirs, len(filteredDirs))
	info.omittedDirs = len(filteredDirs) - probeLimit

	for i := 0; i < probeLimit; i++ {
		if ctx.Err() != nil {
			info.timedOut = true
			info.omittedDirs += probeLimit - i
			break
		}
		name := filteredDirs[i].Name()
		td := treeDirEntry{name: name}

		children, err := os.ReadDir(filepath.Join(dir, name))
		if err == nil && len(children) > 0 {
			sortDirEntries(children)
			for _, c := range children {
				cn := c.Name()
				if c.IsDir() {
					if _, skip := ignoreDirs[cn]; skip {
						continue
					}
					cn += "/"
				} else if cn == ".DS_Store" || cn == ".git" {
					continue
				}
				if len(td.children) < maxChildren {
					td.children = append(td.children, cn)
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
	if len(info.dirs) == 0 && len(info.files) == 0 && !info.timedOut {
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

	// Full mode: 2-level directories + 1 compact comma-separated root files line.
	const maxRootFiles = 20
	avail := capBytes - used

	filesReserve := 0
	if len(info.files) > 0 {
		idealFiles := formatCompactCSVLine("  ", info.files, maxRootFiles, avail)
		if idealFiles != "" {
			filesReserve = min(len(idealFiles)+1, max(96, avail/4))
			if filesReserve > avail/2 && len(info.dirs) > 0 {
				filesReserve = avail / 2
			}
		}
	}

	dirLimit := capBytes - filesReserve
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
		dl := formatDirEntryLine(d, lineAvail)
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
		if filesAvail := capBytes - used - 1; filesAvail >= 8 {
			if fl := formatCompactCSVLine("  ", info.files, maxRootFiles, filesAvail); fl != "" {
				lines = append(lines, fl)
			}
		}
	}

	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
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

func sortDirEntries(entries []os.DirEntry) {
	sort.Slice(entries, func(i, j int) bool {
		di, dj := entries[i].IsDir(), entries[j].IsDir()
		if di != dj {
			return di
		}
		return entries[i].Name() < entries[j].Name()
	})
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
			if e.IsDir() {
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
