package snapshot

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Multi-root secondary workspace summaries
// ---------------------------------------------------------------------------

func probeSecondaryRoots(ctx context.Context, dirs []string, gitTimeout time.Duration) ([]string, int) {
	const maxSecondary = 3
	limit := min(maxSecondary, len(dirs))
	extra := len(dirs) - limit

	subTimeout := gitTimeout
	if subTimeout <= 0 {
		subTimeout = 600 * time.Millisecond
	}
	results := make([]string, limit)
	var wg sync.WaitGroup
	wg.Add(limit)
	for i := 0; i < limit; i++ {
		i := i
		dir := dirs[i]
		go func() {
			defer wg.Done()
			results[i] = probeOneSecondaryRoot(ctx, dir, subTimeout)
		}()
	}
	wg.Wait()

	var nonEmpty []string
	for _, r := range results {
		if r != "" {
			nonEmpty = append(nonEmpty, r)
		}
	}
	return nonEmpty, extra
}

func probeOneSecondaryRoot(ctx context.Context, dir string, timeout time.Duration) string {
	name := sanitizeRepoText(filepath.Base(dir), 64)
	meta := inspectGitMeta(dir)
	if meta == nil {
		if hasJujutsuDir(dir) {
			return fmt.Sprintf("%s (jj)", name)
		}
		return name
	}

	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	statusOut, err := runGit(subCtx, dir, "status", "--porcelain=v1", "-b", "--untracked-files=normal")
	if err != nil || statusOut == "" {
		br := sanitizeRepoText(formatHeadLabel(meta.headBranch, meta.headDetached), 48)
		return fmt.Sprintf("%s (%s)", name, br)
	}

	branch := ""
	dirtyCount := 0
	for _, line := range strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n") {
		if strings.HasPrefix(line, "## ") {
			branch, _, _, _ = parseStatusBranch(line[3:])
			branch = sanitizeRepoText(branch, 48)
			continue
		}
		if strings.TrimSpace(line) != "" {
			dirtyCount++
		}
	}
	if branch == "" {
		branch = sanitizeRepoText(formatHeadLabel(meta.headBranch, meta.headDetached), 48)
	}
	if dirtyCount == 0 {
		return fmt.Sprintf("%s (%s, clean)", name, branch)
	}
	return fmt.Sprintf("%s (%s, %d dirty)", name, branch, dirtyCount)
}

func formatAlsoLine(items []string, extra int, maxBytes int) string {
	const prefix = "also: "
	if len(items) == 0 || maxBytes <= len(prefix)+4 {
		return ""
	}
	var b strings.Builder
	b.WriteString(prefix)
	shown := 0
	for i, it := range items {
		sep := ""
		if shown > 0 {
			sep = ", "
		}
		rem := (len(items) - (i + 1)) + extra
		suffix := ""
		if rem > 0 {
			suffix = fmt.Sprintf(", +%d more", rem)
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
	if rem := (len(items) - shown) + extra; rem > 0 {
		suffix := fmt.Sprintf(", +%d more", rem)
		if b.Len()+len(suffix) <= maxBytes {
			b.WriteString(suffix)
		}
	}
	return b.String()
}
