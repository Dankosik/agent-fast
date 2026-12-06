package snapshot

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Dankosik/agent-fast/internal/budget"
)

func formatHeaderGit(primaryDir string, g gitProbeResult, opts Options, capBytes int) string {
	name := sanitizeRepoText(filepath.Base(primaryDir), 64)
	if g.meta != nil && g.meta.subpath != "" && g.meta.gitRoot != "" {
		rootName := sanitizeRepoText(filepath.Base(g.meta.gitRoot), 64)
		name = fmt.Sprintf("%s (%s)", rootName, sanitizeRepoText(g.meta.subpath, 64))
	}
	header := fmt.Sprintf("%s %s", snapshotHeaderPrefix(opts), name)
	if len(header) > capBytes {
		return budget.SliceUTF8Bytes(header, capBytes)
	}

	lines := []string{header}
	used := len(header)

	appendLine := func(line string) bool {
		if line == "" {
			return false
		}
		if used+1+len(line) > capBytes {
			return false
		}
		lines = append(lines, line)
		used += 1 + len(line)
		return true
	}

	if g.meta == nil {
		if hasJujutsuDir(primaryDir) {
			appendLine("vcs: jj")
		}
		return strings.Join(lines, "\n")
	}

	// 1. git: <branch> [@<sha>] (<summary>)
	branch := g.branch
	if branch == "" {
		if g.meta.headBranch != "" {
			if g.meta.isUnborn {
				branch = g.meta.headBranch + " (unborn)"
			} else {
				branch = g.meta.headBranch
			}
		} else if g.meta.headDetached != "" {
			branch = "HEAD (detached)"
		}
	}
	if branch != "" {
		shaPart := ""
		if g.headSHA != "" {
			shaPart = " @" + g.headSHA
		}
		var statusParts []string
		if g.meta.opState != "" {
			statusParts = append(statusParts, g.meta.opState)
		}
		if g.meta.hasJJ {
			statusParts = append(statusParts, "jj")
		}
		if g.upstreamGone {
			statusParts = append(statusParts, "upstream gone")
		} else if g.upstreamAhead > 0 && g.upstreamBehind > 0 {
			statusParts = append(statusParts, fmt.Sprintf("upstream +%d/-%d", g.upstreamAhead, g.upstreamBehind))
		} else if g.upstreamAhead > 0 {
			statusParts = append(statusParts, fmt.Sprintf("upstream +%d", g.upstreamAhead))
		} else if g.upstreamBehind > 0 {
			statusParts = append(statusParts, fmt.Sprintf("upstream -%d", g.upstreamBehind))
		}
		if g.conflictCount > 0 {
			statusParts = append(statusParts, pluralCount(g.conflictCount, "conflict", "conflicts"))
		}
		if g.statusOK {
			if len(g.dirty) == 0 {
				statusParts = append(statusParts, "clean")
			} else {
				statusParts = append(statusParts, fmt.Sprintf("%d dirty", len(g.dirty)))
			}
		} else if g.statusTimedOut {
			statusParts = append(statusParts, "status timeout")
		}
		if g.meta.stashCount > 0 {
			statusParts = append(statusParts, pluralCount(g.meta.stashCount, "stash", "stashes"))
		}
		if g.meta.uninitSubmodules > 0 {
			statusParts = append(statusParts, pluralCount(g.meta.uninitSubmodules, "uninit submodule", "uninit submodules"))
		}
		if g.meta.hasLFS {
			statusParts = append(statusParts, "lfs")
		}
		paren := strings.Join(statusParts, ", ")
		gitLine := fmt.Sprintf("git: %s%s", branch, shaPart)
		if paren != "" {
			gitLine = fmt.Sprintf("%s (%s)", gitLine, paren)
		}
		if !appendLine(gitLine) {
			if avail := capBytes - used - 1; avail >= 16 {
				appendLine(budget.SliceUTF8Bytes(gitLine, avail-3) + "...")
			}
		}
	}

	// 2. vs <base>: +A/-B commits[, K files (+X/-Y)] (non-default branches only).
	if g.hasBaseDiff && g.meta.baseRef != "" {
		diffPart := ""
		if g.diffFiles > 0 {
			fileWord := "files"
			if g.diffFiles == 1 {
				fileWord = "file"
			}
			diffPart = fmt.Sprintf(", %d %s (+%d/-%d)", g.diffFiles, fileWord, g.diffIns, g.diffDel)
		}
		vsLine := fmt.Sprintf("  vs %s: +%d/-%d commits%s", g.meta.baseRef, g.baseAhead, g.baseBehind, diffPart)
		appendLine(vsLine)
	}

	// 3. wt: capped at 130 B so long worktree lists never starve dirty:/commits:.
	if len(g.worktrees) > 1 || (len(g.worktrees) >= 1 && g.worktreeOverflow > 0) {
		if avail := capBytes - used - 1; avail >= 16 {
			wtCap := min(130, avail)
			wtLine := formatWorktreesLine(g.worktrees, g.worktreeOverflow, wtCap)
			appendLine(wtLine)
		}
	}

	// Compact mode and Claude delta (unless PostCompact git details are requested)
	// omit dirty file list & commits echo.
	if opts.Compact || (opts.Agent == AgentClaude && !opts.IncludeGitDetails) {
		return strings.Join(lines, "\n")
	}

	showCommits := len(g.commits) > 0 && (opts.Agent != AgentAgy || opts.IncludeGitDetails)

	// Reserve room for commits if present so a huge dirty list does not starve commits.
	commitReserve := 0
	if showCommits {
		commitReserve = min(125, max(0, (capBytes-used)/2))
	}

	// 4. dirty: compact file list (<=6, or <=12 in PostCompact Artifact Trail mode)
	// or top-level dir aggregation above that threshold.
	if len(g.dirty) > 0 {
		dirtyBudget := capBytes - used - 1 - commitReserve
		if dirtyBudget >= 24 {
			dirtyLines := formatDirtyLinesMode(g.dirty, dirtyBudget, opts.PostCompact)
			for _, dl := range dirtyLines {
				appendLine(dl)
			}
		}
	}

	// 5. commits: up to 2 recent commits (omitted on Antigravity unless IncludeGitDetails).
	if showCommits {
		commitBudget := capBytes - used - 1
		commitLines := formatCommitsLines(g.commits, commitBudget)
		for _, cl := range commitLines {
			appendLine(cl)
		}
	}

	return strings.Join(lines, "\n")
}

func formatWorktreesLine(wts []worktreeInfo, overflow int, maxBytes int) string {
	const maxShow = 4
	prefix := "  wt: "
	if len(wts) == 0 || maxBytes <= len(prefix)+4 {
		return ""
	}

	mainName := ""
	for _, w := range wts {
		if w.isMain {
			mainName = w.name
			break
		}
	}

	// Compute display names: trim redundant "<mainName>." prefix and disambiguate duplicates.
	names := make([]string, len(wts))
	counts := make(map[string]int, len(wts))
	for i, w := range wts {
		n := w.name
		if !w.isMain && mainName != "" && strings.HasPrefix(n, mainName+".") && len(n) > len(mainName)+1 {
			n = n[len(mainName)+1:]
		}
		names[i] = n
		counts[n]++
	}
	for i, w := range wts {
		if counts[names[i]] > 1 && !w.isMain && w.path != "" {
			names[i] = disambiguateWorktreeName(names[i], w.path)
		}
	}

	limit := min(maxShow, len(wts))
	items := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		w := wts[i]
		star := ""
		if w.isCurrent {
			star = "*"
		}
		if w.branch != "" {
			items = append(items, fmt.Sprintf("%s%s [%s]", names[i], star, w.branch))
		} else {
			items = append(items, fmt.Sprintf("%s%s", names[i], star))
		}
	}

	totalWTs := len(wts) + overflow
	extraSuffix := func(shownCount, extra int) string {
		if extra <= 0 {
			return ""
		}
		if overflow > 0 {
			// Only label as "linked" when all omitted worktrees are linked (i.e. main was not dropped).
			for j := shownCount; j < len(wts); j++ {
				if wts[j].isMain {
					return fmt.Sprintf(" (+%d other)", extra)
				}
			}
			return fmt.Sprintf(" (+%d linked)", extra)
		}
		return fmt.Sprintf(", +%d", extra)
	}

	var b strings.Builder
	b.WriteString(prefix)
	shown := 0
	for i, it := range items {
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		remAfter := totalWTs - (i + 1)
		suffix := extraSuffix(i+1, remAfter)
		if b.Len()+len(sep)+len(it)+len(suffix) > maxBytes {
			break
		}
		b.WriteString(sep)
		b.WriteString(it)
		shown++
	}
	if shown == 0 {
		// Always try to emit at least the current worktree (closing any open '[' cleanly).
		suffix := extraSuffix(1, totalWTs-1)
		avail := maxBytes - len(prefix) - len(suffix)
		if avail < 12 {
			return ""
		}
		trimmed := trimListLine(items[0], avail)
		if trimmed == "" {
			return ""
		}
		b.WriteString(trimmed)
		b.WriteString(suffix)
		return b.String()
	}
	if extra := totalWTs - shown; extra > 0 {
		b.WriteString(extraSuffix(shown, extra))
	}
	return b.String()
}

func disambiguateWorktreeName(name, wtPath string) string {
	slash := filepath.ToSlash(wtPath)
	switch {
	case strings.Contains(slash, "/.codex/worktrees/"):
		return "codex/" + name
	case strings.Contains(slash, "/.claude/worktrees/"):
		return ".claude/" + name
	default:
		parent := sanitizeRepoText(filepath.Base(filepath.Dir(wtPath)), 40)
		if parent != "" && parent != "." && parent != "/" {
			return parent + "/" + name
		}
		return name
	}
}

func formatDirtyLines(dirty []string, maxBytes int) []string {
	return formatDirtyLinesMode(dirty, maxBytes, false)
}

func formatDirtyLinesMode(dirty []string, maxBytes int, postCompact bool) []string {
	if len(dirty) == 0 {
		return nil
	}
	listThreshold := 6
	maxEntries := 8
	maxLines := 2
	if postCompact {
		listThreshold = 12
		maxEntries = 12
		maxLines = 3
	}
	if len(dirty) > listThreshold {
		if agg := formatDirtyAggregated(dirty, maxBytes); agg != "" {
			return []string{agg}
		}
		return nil
	}
	return formatDirtyFileList(dirty, maxBytes, maxEntries, maxLines)
}

func formatDirtyAggregated(dirty []string, maxBytes int) string {
	prefix := fmt.Sprintf("  dirty: %d files (", len(dirty))
	if maxBytes < len(prefix)+5 {
		short := fmt.Sprintf("  dirty: %d files", len(dirty))
		if len(short) <= maxBytes {
			return short
		}
		return ""
	}

	counts := make(map[string]int)
	for _, entry := range dirty {
		counts[dirtyEntryBucket(entry)]++
	}

	type bucket struct {
		name  string
		count int
	}
	buckets := make([]bucket, 0, len(counts))
	for k, v := range counts {
		buckets = append(buckets, bucket{name: k, count: v})
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].count != buckets[j].count {
			return buckets[i].count > buckets[j].count
		}
		return buckets[i].name < buckets[j].name
	})

	if len(buckets) == 1 && buckets[0].name == "root" {
		line := fmt.Sprintf("  dirty: %d files (root)", len(dirty))
		if len(line) <= maxBytes {
			return line
		}
		return fmt.Sprintf("  dirty: %d files", len(dirty))
	}

	dirtyRemClosing := func(shownCount int) string {
		rem := len(buckets) - shownCount
		if rem <= 0 {
			return ")"
		}
		hasRoot := false
		for j := shownCount; j < len(buckets); j++ {
			if buckets[j].name == "root" {
				hasRoot = true
				break
			}
		}
		if hasRoot {
			return fmt.Sprintf(", +%d more)", rem)
		}
		if rem == 1 {
			return ", +1 dir)"
		}
		return fmt.Sprintf(", +%d dirs)", rem)
	}

	var b strings.Builder
	b.WriteString(prefix)
	const maxBuckets = 5
	limit := min(maxBuckets, len(buckets))
	shown := 0
	for i := 0; i < limit; i++ {
		bk := buckets[i]
		part := fmt.Sprintf("%s %d", bk.name, bk.count)
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		closing := dirtyRemClosing(i + 1)
		if b.Len()+len(sep)+len(part)+len(closing) > maxBytes {
			break
		}
		b.WriteString(sep)
		b.WriteString(part)
		shown++
	}
	if shown == 0 {
		short := fmt.Sprintf("  dirty: %d files", len(dirty))
		if len(short) <= maxBytes {
			return short
		}
		return ""
	}
	b.WriteString(dirtyRemClosing(shown))
	return b.String()
}

func dirtyEntryBucket(entry string) string {
	path := strings.TrimSpace(entry)
	if idx := strings.IndexByte(path, ' '); idx > 0 {
		path = strings.TrimSpace(path[idx+1:])
	}
	if arrow := strings.Index(path, " -> "); arrow >= 0 {
		path = strings.TrimSpace(path[arrow+4:])
	}
	path = strings.Trim(path, `"`)
	path = filepath.ToSlash(path)
	if slash := strings.IndexByte(path, '/'); slash > 0 {
		return path[:slash+1]
	}
	return "root"
}

func formatDirtyFileList(dirty []string, maxBytes, maxEntries, maxLines int) []string {
	const (
		line1Pref = "  dirty: "
		lineNPref = "    "
		maxLineW  = 118
	)
	if len(dirty) == 0 || maxBytes < len(line1Pref)+6 {
		return nil
	}
	if maxLines < 1 {
		maxLines = 1
	}

	total := len(dirty)
	capEntries := min(maxEntries, total)

	var (
		lines      []string
		cur        strings.Builder
		usedBytes  int
		shown      int
		lineNum    = 1
		curMaxLine = min(maxLineW, maxBytes)
	)
	cur.WriteString(line1Pref)

	for i := 0; i < capEntries; i++ {
		item := dirty[i]
		sep := ""
		if (lineNum == 1 && cur.Len() > len(line1Pref)) || (lineNum > 1 && cur.Len() > len(lineNPref)) {
			sep = ", "
		}
		remAfter := total - (i + 1)
		suffixLen := 0
		if remAfter > 0 {
			suffixLen = len(fmt.Sprintf(", ... (+%d more)", remAfter))
		}

		// Does item fit on current line AND inside total maxBytes?
		totalIfAdded := usedBytes + cur.Len() + len(sep) + len(item) + suffixLen
		if lineNum > 1 {
			totalIfAdded += len(lines) // newlines between emitted lines and cur
		}
		fitsLine := cur.Len()+len(sep)+len(item)+suffixLen <= curMaxLine
		fitsTotal := totalIfAdded <= maxBytes

		if fitsLine && fitsTotal {
			cur.WriteString(sep)
			cur.WriteString(item)
			shown++
			continue
		}

		// Try wrapping to the next line if budget allows and we already placed >=1 item.
		if lineNum < maxLines && shown > 0 {
			prev := cur.String()
			newUsed := usedBytes + len(prev)
			if len(lines) > 0 {
				newUsed++ // newline before prev
			}
			remTotal := maxBytes - newUsed - 1 // newline before next line
			nextCap := min(maxLineW, remTotal)
			if nextCap >= len(lineNPref)+len(item)+suffixLen {
				lines = append(lines, prev)
				usedBytes = newUsed
				lineNum++
				cur.Reset()
				cur.WriteString(lineNPref)
				curMaxLine = nextCap
				cur.WriteString(item)
				shown++
				continue
			}
		}

		// If nothing fit on line 1 yet, try slicing the first item so dirty isn't empty.
		if shown == 0 {
			avail := maxBytes - cur.Len() - suffixLen
			if avail >= 8 {
				cur.WriteString(budget.SliceUTF8Bytes(item, avail-3))
				cur.WriteString("...")
				shown++
			}
		}
		break
	}

	if shown == 0 {
		return nil
	}
	if extra := total - shown; extra > 0 {
		suffix := fmt.Sprintf(", ... (+%d more)", extra)
		sepBytes := 0
		if len(lines) > 0 {
			sepBytes = 1
		}
		if usedBytes+sepBytes+cur.Len()+len(suffix) <= maxBytes {
			cur.WriteString(suffix)
		}
	}
	lines = append(lines, cur.String())
	return lines
}

func formatCommitsLines(commits []commitEntry, maxBytes int) []string {
	if len(commits) == 0 || maxBytes < len("commits:\n  1234567 a") {
		return nil
	}
	out := []string{"commits:"}
	used := len("commits:")
	limit := min(2, len(commits))

	for i := 0; i < limit; i++ {
		c := commits[i]
		line := "  " + c.sha
		if c.subject != "" {
			line += " " + c.subject
		}
		if len(line) > 78 {
			line = budget.SliceUTF8Bytes(line, 75) + "..."
		}
		avail := maxBytes - used - 1
		if avail < len("  "+c.sha)+4 {
			break
		}
		if len(line) > avail {
			line = budget.SliceUTF8Bytes(line, avail-3) + "..."
		}
		out = append(out, line)
		used += 1 + len(line)
	}
	if len(out) == 1 {
		return nil
	}
	return out
}
