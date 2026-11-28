package snapshot

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Dankosik/agent-fast/internal/budget"
)

// ---------------------------------------------------------------------------
// Non-git meta-workspace (multi-repo directory) & large container detection
// Pure-Go filesystem scan: 0 subprocess spawns, ~1-3 ms even on 300+ dirs.
// ---------------------------------------------------------------------------

const largeContainerDirThreshold = 50

type childRepoEntry struct {
	name   string
	branch string
}

// tryBuildNonGitWorkspace checks whether a non-git primaryDir is either:
//   - a large container (>50 non-ignored child directories), or
//   - a multi-repo meta-workspace (>=2 child git repos/worktrees, <=50 dirs).
//
// Returns ("", false) for ordinary non-git project directories (or directories
// carrying their own root project manifest) so they flow through the standard
// project-meta + tree pipeline.
func tryBuildNonGitWorkspace(primaryDir string, getAlso func() ([]string, int), opts Options) (string, bool) {
	entries, err := os.ReadDir(primaryDir)
	if err != nil {
		return "", false
	}

	var childDirs []string
	var rootFiles []string
	for _, e := range entries {
		name := e.Name()
		if isDirEntryDir(primaryDir, e) {
			if _, skip := ignoreDirs[name]; skip {
				continue
			}
			childDirs = append(childDirs, name)
		} else {
			if isIgnoredRootFile(name) {
				continue
			}
			rootFiles = append(rootFiles, name)
		}
	}

	if hasRootProjectManifest(rootFiles) {
		return "", false
	}

	sort.Slice(childDirs, func(i, j int) bool {
		return compareNamesNonDotFirst(childDirs[i], childDirs[j])
	})
	sort.Slice(rootFiles, func(i, j int) bool {
		return compareNamesNonDotFirst(rootFiles[i], rootFiles[j])
	})

	// 1. Large container mode (>50 child dirs): fast Stat-only classification.
	if len(childDirs) > largeContainerDirThreshold {
		var alsoItems []string
		var alsoExtra int
		if getAlso != nil {
			alsoItems, alsoExtra = getAlso()
		}
		return formatLargeContainer(primaryDir, childDirs, alsoItems, alsoExtra, opts), true
	}

	// 2. Meta-workspace mode: classify children by .git dir (repo) vs .git file (worktree).
	var repos []childRepoEntry
	var worktrees []childRepoEntry
	var otherDirs []string

	for _, name := range childDirs {
		childPath := filepath.Join(primaryDir, name)
		st, err := os.Stat(filepath.Join(childPath, ".git"))
		if err != nil {
			otherDirs = append(otherDirs, sanitizeRepoText(name, 64)+"/")
			continue
		}
		if st.IsDir() {
			br, det := parseGitHead(filepath.Join(childPath, ".git", "HEAD"))
			repos = append(repos, childRepoEntry{
				name:   sanitizeRepoText(name, 64),
				branch: sanitizeRepoText(formatHeadLabel(br, det), 64),
			})
		} else {
			br := ""
			if raw, err := readSmallFile(filepath.Join(childPath, ".git"), 4096); err == nil {
				if gd := parseGitDirFile(string(raw), childPath); gd != "" {
					b, d := parseGitHead(filepath.Join(gd, "HEAD"))
					br = formatHeadLabel(b, d)
				}
			}
			worktrees = append(worktrees, childRepoEntry{
				name:   sanitizeRepoText(name, 64),
				branch: sanitizeRepoText(br, 64),
			})
		}
	}

	if len(repos)+len(worktrees) < 2 {
		return "", false
	}

	var alsoItems []string
	var alsoExtra int
	if getAlso != nil {
		alsoItems, alsoExtra = getAlso()
	}
	return formatMetaWorkspace(primaryDir, repos, worktrees, otherDirs, rootFiles, alsoItems, alsoExtra, opts), true
}

func hasRootProjectManifest(rootFiles []string) bool {
	for _, name := range rootFiles {
		switch name {
		case "go.mod", "Cargo.toml", "package.json", "pyproject.toml",
			"pom.xml", "build.gradle", "build.gradle.kts",
			"CMakeLists.txt", "meson.build",
			"MODULE.bazel", "WORKSPACE.bazel", "WORKSPACE",
			"Gemfile", "mix.exs", "composer.json", "Package.swift":
			return true
		}
	}
	return false
}

func snapshotHeaderPrefix(opts Options) string {
	if opts.CwdChanged {
		return "[Workspace Snapshot (cwd changed)]"
	}
	if opts.PostCompact {
		return "[Workspace Snapshot (after compaction)]"
	}
	return "[Workspace Snapshot (at session start)]"
}

func formatLargeContainer(primaryDir string, childDirs []string, alsoItems []string, alsoExtra int, opts Options) string {
	maxBytes := opts.MaxBytes
	var repoNames []string
	wtCount := 0
	otherCount := 0

	for _, name := range childDirs {
		st, err := os.Stat(filepath.Join(primaryDir, name, ".git"))
		if err != nil {
			otherCount++
			continue
		}
		if st.IsDir() {
			repoNames = append(repoNames, sanitizeRepoText(name, 64))
		} else {
			wtCount++
		}
	}

	header := fmt.Sprintf("%s %s (container: %d dirs)", snapshotHeaderPrefix(opts), sanitizeRepoText(filepath.Base(primaryDir), 64), len(childDirs))
	lines := []string{header}
	used := len(header)

	var parts []string
	if len(repoNames) > 0 {
		parts = append(parts, pluralCount(len(repoNames), "git repo", "git repos"))
	}
	if wtCount > 0 {
		parts = append(parts, pluralCount(wtCount, "worktree", "worktrees"))
	}
	if otherCount > 0 {
		parts = append(parts, pluralCount(otherCount, "other dir", "other dirs"))
	}
	if len(parts) > 0 {
		sumLine := "summary: " + strings.Join(parts, ", ")
		if used+1+len(sumLine) <= maxBytes {
			lines = append(lines, sumLine)
			used += 1 + len(sumLine)
		}
	}

	alsoLine := ""
	if len(alsoItems) > 0 {
		alsoCap := 120
		if opts.Compact {
			alsoCap = 80
		}
		if rem := maxBytes - used - 1; rem > 24 {
			alsoLine = formatAlsoLine(alsoItems, alsoExtra, min(alsoCap, rem/2))
		}
	}

	avail := maxBytes - used - 1
	if alsoLine != "" {
		avail -= 1 + len(alsoLine)
	}
	if len(repoNames) > 0 && avail >= 16 {
		if sample := formatCompactCSVLine("repos: ", repoNames, 12, avail); sample != "" {
			lines = append(lines, sample)
		}
	} else if len(childDirs) > 0 && avail >= 16 {
		safeDirs := make([]string, 0, min(12, len(childDirs)))
		for i := 0; i < len(childDirs) && i < 12; i++ {
			if s := sanitizeRepoText(childDirs[i], 64); s != "" {
				safeDirs = append(safeDirs, s)
			}
		}
		if sample := formatCompactCSVLine("dirs: ", safeDirs, 12, avail); sample != "" {
			lines = append(lines, sample)
		}
	}
	if alsoLine != "" {
		lines = append(lines, alsoLine)
	}

	out := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(out) > maxBytes {
		return budget.TruncateUTF8(out, maxBytes)
	}
	return out
}

func formatMetaWorkspace(
	primaryDir string,
	repos []childRepoEntry,
	worktrees []childRepoEntry,
	otherDirs []string,
	rootFiles []string,
	alsoItems []string,
	alsoExtra int,
	opts Options,
) string {
	maxBytes := opts.MaxBytes

	var counts []string
	if len(repos) > 0 {
		counts = append(counts, pluralCount(len(repos), "repo", "repos"))
	}
	if len(worktrees) > 0 {
		counts = append(counts, pluralCount(len(worktrees), "worktree", "worktrees"))
	}
	header := fmt.Sprintf("%s %s (multi-repo workspace: %s)", snapshotHeaderPrefix(opts), sanitizeRepoText(filepath.Base(primaryDir), 64), strings.Join(counts, ", "))
	if len(header) > maxBytes {
		return budget.SliceUTF8Bytes(header, maxBytes)
	}

	lines := []string{header}
	used := len(header)

	alsoLine := ""
	if len(alsoItems) > 0 {
		alsoCap := 120
		if opts.Compact {
			alsoCap = 80
		}
		if rem := maxBytes - used - 1; rem > 24 {
			alsoLine = formatAlsoLine(alsoItems, alsoExtra, min(alsoCap, rem/3))
		}
	}
	effectiveCap := maxBytes
	if alsoLine != "" {
		effectiveCap -= 1 + len(alsoLine)
	}

	// Reserve budget for worktrees and other dirs so a large repo list does not hide them.
	wtReserve := 0
	if len(worktrees) > 0 && !opts.Compact {
		wtReserve = min(220, max(60, (effectiveCap-used)/4))
	}
	otherReserve := 0
	if len(otherDirs) > 0 && !opts.Compact {
		otherReserve = min(90, max(36, (effectiveCap-used)/8))
	}

	if len(repos) > 0 {
		repoItems := make([]string, len(repos))
		for i, r := range repos {
			if r.branch != "" {
				repoItems[i] = fmt.Sprintf("%s [%s]", r.name, r.branch)
			} else {
				repoItems[i] = r.name
			}
		}
		repoBudget := effectiveCap - used - 1 - wtReserve - otherReserve
		if repoBudget < 48 {
			repoBudget = effectiveCap - used - 1
		}
		repoLines := formatWrappedSection("repos:", "  ", repoItems, 96, repoBudget)
		for _, rl := range repoLines {
			lines = append(lines, rl)
			used += 1 + len(rl)
		}
	}

	if len(worktrees) > 0 && effectiveCap-used-1 >= 24 {
		wtItems := make([]string, len(worktrees))
		for i, w := range worktrees {
			if w.branch != "" {
				wtItems[i] = fmt.Sprintf("%s [%s]", w.name, w.branch)
			} else {
				wtItems[i] = w.name
			}
		}
		wtBudget := effectiveCap - used - 1 - otherReserve
		if wtBudget < 32 {
			wtBudget = effectiveCap - used - 1
		}
		if opts.Compact {
			if wl := formatCompactCSVLine("worktrees: ", wtItems, 6, wtBudget); wl != "" {
				lines = append(lines, wl)
				used += 1 + len(wl)
			}
		} else {
			wtLines := formatWrappedSection("worktrees:", "  ", wtItems, 96, wtBudget)
			for _, wl := range wtLines {
				lines = append(lines, wl)
				used += 1 + len(wl)
			}
		}
	}

	if len(otherDirs) > 0 {
		if rem := effectiveCap - used - 1; rem >= 20 {
			if ol := formatCompactCSVLine("other dirs: ", otherDirs, 10, rem); ol != "" {
				lines = append(lines, ol)
				used += 1 + len(ol)
			}
		}
	}

	if len(rootFiles) > 0 && !opts.Compact {
		if rem := effectiveCap - used - 1; rem >= 16 {
			safeFiles := make([]string, 0, len(rootFiles))
			for _, f := range rootFiles {
				if s := sanitizeRepoText(f, 64); s != "" {
					safeFiles = append(safeFiles, s)
				}
			}
			if fl := formatCompactCSVLine("files: ", safeFiles, 10, rem); fl != "" {
				lines = append(lines, fl)
				used += 1 + len(fl)
			}
		}
	}

	if alsoLine != "" {
		lines = append(lines, alsoLine)
	}

	out := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(out) > maxBytes {
		return budget.TruncateUTF8(out, maxBytes)
	}
	return out
}

func formatWrappedSection(heading, indent string, items []string, lineWidth, maxBytes int) []string {
	if len(items) == 0 || maxBytes < len(heading)+1+len(indent)+6 {
		return nil
	}
	out := []string{heading}
	used := len(heading)
	shown := 0

	var cur strings.Builder
	cur.WriteString(indent)

	flushLine := func() {
		l := cur.String()
		out = append(out, l)
		used += 1 + len(l)
		cur.Reset()
		cur.WriteString(indent)
	}

	for i, it := range items {
		sep := ""
		if cur.Len() > len(indent) {
			sep = ", "
		}
		remAfter := len(items) - (i + 1)
		suffixLen := 0
		if remAfter > 0 {
			suffixLen = len(fmt.Sprintf(", +%d more", remAfter))
		}

		fitsLine := cur.Len()+len(sep)+len(it)+suffixLen <= lineWidth
		fitsTotal := used+1+cur.Len()+len(sep)+len(it)+suffixLen <= maxBytes

		if fitsLine && fitsTotal {
			cur.WriteString(sep)
			cur.WriteString(it)
			shown++
			continue
		}

		// Wrap to next line if current line already has items.
		if cur.Len() > len(indent) {
			flushLine()
			if used+1+len(indent)+len(it)+suffixLen <= maxBytes {
				cur.WriteString(it)
				shown++
				continue
			}
			// Doesn't fit on new line either — attach overflow suffix to previous line.
			break
		}

		// Single item wider than lineWidth: allow on its own line if it fits maxBytes.
		if used+1+len(indent)+len(it)+suffixLen <= maxBytes {
			cur.WriteString(it)
			shown++
			flushLine()
			continue
		}
		// Still too wide: truncate item cleanly (closing any open '[' bracket) if nothing shown yet.
		if shown == 0 {
			avail := maxBytes - used - 1 - len(indent) - suffixLen
			if avail >= 12 {
				if trimmed := trimListLine(it, avail); trimmed != "" {
					cur.WriteString(trimmed)
					shown++
				}
			} else if avail >= 8 {
				cur.WriteString(budget.SliceUTF8Bytes(it, avail-3) + "...")
				shown++
			}
		}
		break
	}

	if cur.Len() > len(indent) {
		if extra := len(items) - shown; extra > 0 {
			suffix := fmt.Sprintf(", +%d more", extra)
			if used+1+cur.Len()+len(suffix) <= maxBytes {
				cur.WriteString(suffix)
			}
		}
		out = append(out, cur.String())
	} else if extra := len(items) - shown; extra > 0 && len(out) > 1 {
		suffix := fmt.Sprintf(", +%d more", extra)
		if used+len(suffix) <= maxBytes {
			out[len(out)-1] += suffix
		}
	}

	if len(out) == 1 {
		return nil
	}
	return out
}

func pluralCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}
