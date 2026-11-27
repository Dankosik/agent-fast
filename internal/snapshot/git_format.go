package snapshot

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Dankosik/agent-fast/internal/budget"
)

func formatHeaderGit(primaryDir string, g gitProbeResult, opts Options, capBytes int) string {
	header := fmt.Sprintf("[Workspace Snapshot] %s", filepath.Base(primaryDir))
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
		return strings.Join(lines, "\n")
	}

	// 1. Subpath when cwd != gitRoot.
	if g.meta.subpath != "" {
		subLine := "subpath: " + g.meta.subpath
		if used+1+len(subLine) <= capBytes {
			appendLine(subLine)
		} else if avail := capBytes - used - 1; avail >= 16 {
			appendLine(budget.SliceUTF8Bytes(subLine, avail-3) + "...")
		}
	}

	// 2. git: <branch> [@<sha>] (<summary>)
	branch := g.branch
	if branch == "" {
		if g.meta.headBranch != "" {
			branch = g.meta.headBranch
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
		if g.upstreamGone {
			statusParts = append(statusParts, "upstream gone")
		} else if g.upstreamAhead > 0 && g.upstreamBehind > 0 {
			statusParts = append(statusParts, fmt.Sprintf("upstream +%d/-%d", g.upstreamAhead, g.upstreamBehind))
		} else if g.upstreamAhead > 0 {
			statusParts = append(statusParts, fmt.Sprintf("upstream +%d", g.upstreamAhead))
		} else if g.upstreamBehind > 0 {
			statusParts = append(statusParts, fmt.Sprintf("upstream -%d", g.upstreamBehind))
		}
		if g.statusOK {
			if len(g.dirty) == 0 {
				statusParts = append(statusParts, "clean")
			} else {
				statusParts = append(statusParts, fmt.Sprintf("%d dirty", len(g.dirty)))
			}
		}
		paren := strings.Join(statusParts, ", ")
		if opts.Agent == AgentClaude && (len(g.dirty) > 0 || g.headSHA != "") {
			if paren != "" {
				paren += "; see gitStatus"
			} else {
				paren = "see gitStatus"
			}
		}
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

	// 3. vs <base>: +A/-B commits, K files (+X/-Y) (non-default branches only).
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

	// 4. wt: up to 4 worktrees when >1.
	if len(g.meta.worktrees) > 1 {
		if avail := capBytes - used - 1; avail >= 16 {
			wtLine := formatWorktreesLine(g.meta.worktrees, avail)
			appendLine(wtLine)
		}
	}

	// Compact mode and Claude delta omit dirty file list & commits echo.
	if opts.Compact || opts.Agent == AgentClaude {
		return strings.Join(lines, "\n")
	}

	// Reserve room for commits if present so a huge dirty list does not starve commits.
	commitReserve := 0
	if len(g.commits) > 0 {
		commitReserve = min(125, max(0, (capBytes-used)/2))
	}

	// 5. dirty: compact 1-2 lines.
	if len(g.dirty) > 0 {
		dirtyBudget := capBytes - used - 1 - commitReserve
		if dirtyBudget >= 24 {
			dirtyLines := formatDirtyLines(g.dirty, dirtyBudget)
			for _, dl := range dirtyLines {
				appendLine(dl)
			}
		}
	}

	// 6. commits: up to 2 recent commits.
	if len(g.commits) > 0 {
		commitBudget := capBytes - used - 1
		commitLines := formatCommitsLines(g.commits, commitBudget)
		for _, cl := range commitLines {
			appendLine(cl)
		}
	}

	return strings.Join(lines, "\n")
}

func formatWorktreesLine(wts []worktreeInfo, maxBytes int) string {
	const maxShow = 4
	prefix := "  wt: "
	if maxBytes <= len(prefix)+4 {
		return ""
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
			items = append(items, fmt.Sprintf("%s%s [%s]", w.name, star, w.branch))
		} else {
			items = append(items, fmt.Sprintf("%s%s", w.name, star))
		}
	}

	var b strings.Builder
	b.WriteString(prefix)
	shown := 0
	for i, it := range items {
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		remAfter := len(wts) - (i + 1)
		suffix := ""
		if remAfter > 0 {
			suffix = fmt.Sprintf(", +%d", remAfter)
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
	if extra := len(wts) - shown; extra > 0 {
		b.WriteString(fmt.Sprintf(", +%d", extra))
	}
	return b.String()
}

func formatDirtyLines(dirty []string, maxBytes int) []string {
	const (
		maxEntries = 8
		line1Pref  = "  dirty: "
		line2Pref  = "    "
		maxLine1   = 118
	)
	if len(dirty) == 0 || maxBytes < len(line1Pref)+6 {
		return nil
	}

	total := len(dirty)
	capEntries := min(maxEntries, total)

	var (
		lines      []string
		cur        strings.Builder
		usedBytes  int
		shown      int
		lineNum    = 1
		curMaxLine = min(maxLine1, maxBytes)
	)
	cur.WriteString(line1Pref)

	for i := 0; i < capEntries; i++ {
		item := dirty[i]
		sep := ""
		if cur.Len() > len(line1Pref) && lineNum == 1 || (lineNum == 2 && cur.Len() > len(line2Pref)) {
			sep = ", "
		}
		remAfter := total - (i + 1)
		suffixLen := 0
		if remAfter > 0 {
			suffixLen = len(fmt.Sprintf(", ... (+%d more)", remAfter))
		}

		// Does item fit on current line AND inside total maxBytes?
		totalIfAdded := usedBytes + cur.Len() + len(sep) + len(item) + suffixLen
		if lineNum == 2 {
			totalIfAdded++ // newline between line 1 and line 2
		}
		fitsLine := cur.Len()+len(sep)+len(item)+suffixLen <= curMaxLine
		fitsTotal := totalIfAdded <= maxBytes

		if fitsLine && fitsTotal {
			cur.WriteString(sep)
			cur.WriteString(item)
			shown++
			continue
		}

		// Try wrapping to line 2 if we are on line 1 and already placed >=1 item.
		if lineNum == 1 && shown > 0 {
			l1 := cur.String()
			remTotal := maxBytes - len(l1) - 1
			line2Cap := min(maxLine1, remTotal)
			if line2Cap >= len(line2Pref)+len(item)+suffixLen {
				lines = append(lines, l1)
				usedBytes = len(l1)
				lineNum = 2
				cur.Reset()
				cur.WriteString(line2Pref)
				curMaxLine = line2Cap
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
		if usedBytes+len(lines)+cur.Len()+len(suffix) <= maxBytes {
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
