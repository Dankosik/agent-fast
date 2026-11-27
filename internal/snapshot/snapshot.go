package snapshot

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
)

// DefaultCompactMaxBytes is the default UTF-8 byte cap when Options.Compact is true.
const DefaultCompactMaxBytes = 500

// Options controls snapshot generation budgets, timeouts, and host-specific formatting.
type Options struct {
	MaxBytes    int
	GitTimeout  time.Duration
	ScanTimeout time.Duration
	Agent       AgentFormat
	Compact     bool
}

// DefaultOptions returns fast, cache-friendly defaults for SessionStart hooks.
func DefaultOptions() Options {
	return Options{
		MaxBytes:    budget.DefaultSnapshotMaxBytes,
		GitTimeout:  600 * time.Millisecond,
		ScanTimeout: 250 * time.Millisecond,
	}
}

func resolveOptions(opts Options) Options {
	if opts.Compact {
		if opts.MaxBytes <= 0 || opts.MaxBytes == budget.DefaultSnapshotMaxBytes {
			opts.MaxBytes = DefaultCompactMaxBytes
		}
	} else if opts.MaxBytes <= 0 {
		opts.MaxBytes = budget.DefaultSnapshotMaxBytes
	}
	if opts.GitTimeout <= 0 {
		opts.GitTimeout = 600 * time.Millisecond
	}
	if opts.ScanTimeout <= 0 {
		opts.ScanTimeout = 250 * time.Millisecond
	}
	return opts
}

// IsUnsafeWorkspaceDir reports whether dir is a broad system/home directory
// that should not be recursively scanned at session startup.
func IsUnsafeWorkspaceDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return true
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return true
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = filepath.Clean(resolved)
	}

	if abs == "/" || abs == "/tmp" || abs == "/private/tmp" || abs == "/var" || abs == "/private/var" || abs == "/Users" || abs == "/home" {
		return true
	}

	var homes []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homes = append(homes, home)
	}
	if u, err := user.Current(); err == nil && u != nil && u.HomeDir != "" {
		homes = append(homes, u.HomeDir)
	}
	for _, home := range homes {
		homeClean := filepath.Clean(home)
		if resolved, err := filepath.EvalSymlinks(homeClean); err == nil {
			homeClean = filepath.Clean(resolved)
		}
		if abs == homeClean {
			return true
		}
	}
	return false
}

// Build collects a concise, 100% cache-deterministic workspace snapshot in parallel.
// Returns "" for unreadable or unsafe directories (e.g., $HOME or /).
func Build(ctx context.Context, workspaceDir string, opts Options) string {
	return BuildMulti(ctx, []string{workspaceDir}, opts)
}

// BuildMulti builds a snapshot for the primary safe workspace root and, when
// additional safe roots are provided, appends a compact "also:" summary for up
// to 3 secondary roots within opts.MaxBytes.
func BuildMulti(ctx context.Context, workspaceDirs []string, opts Options) string {
	opts = resolveOptions(opts)

	safeRoots := filterSafeRoots(workspaceDirs)
	if len(safeRoots) == 0 {
		return ""
	}
	primaryDir := safeRoots[0]
	secondaryDirs := safeRoots[1:]

	// Pure-Go .git inspection runs once upfront (~0.2-0.5 ms, 0 spawns) so git,
	// project-meta, and codegraph probes all share gitRoot/worktree metadata.
	gMeta := inspectGitMeta(primaryDir)
	gitRoot := ""
	if gMeta != nil {
		gitRoot = gMeta.gitRoot
	}

	var (
		wg        sync.WaitGroup
		gitRes    gitProbeResult
		treeRes   treeInfo
		metaRes   projectMetaResult
		alsoItems []string
		alsoExtra int
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		if gMeta == nil {
			return
		}
		gitCtx, cancel := context.WithTimeout(ctx, opts.GitTimeout)
		defer cancel()
		gitRes = probeGit(gitCtx, primaryDir, gMeta, opts)
	}()

	go func() {
		defer wg.Done()
		scanCtx, cancel := context.WithTimeout(ctx, opts.ScanTimeout)
		defer cancel()
		treeRes = probeTree(scanCtx, primaryDir, opts.Agent, opts.Compact)
	}()

	go func() {
		defer wg.Done()
		metaRes = probeProjectMeta(primaryDir, gitRoot, opts.Agent)
	}()

	if len(secondaryDirs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			alsoItems, alsoExtra = probeSecondaryRoots(ctx, secondaryDirs, opts.GitTimeout)
		}()
	}

	wg.Wait()

	codegraphLine := probeCodeGraph(primaryDir, gMeta, gitRes.headCommitTime)
	return assembleSnapshot(primaryDir, gitRes, codegraphLine, metaRes, treeRes, alsoItems, alsoExtra, opts)
}

func filterSafeRoots(dirs []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		if IsUnsafeWorkspaceDir(d) {
			continue
		}
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			continue
		}
		key := canonicalPath(abs)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, filepath.Clean(abs))
	}
	return out
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return canonicalPath(a) == canonicalPath(b)
}

// ---------------------------------------------------------------------------
// Section assembly & strict per-section byte budgeting
// ---------------------------------------------------------------------------

func assembleSnapshot(
	primaryDir string,
	gitRes gitProbeResult,
	codegraphLine string,
	metaRes projectMetaResult,
	treeRes treeInfo,
	alsoItems []string,
	alsoExtra int,
	opts Options,
) string {
	maxBytes := opts.MaxBytes

	// Reserve 1 byte per section newline separator so that when maxBytes >= 1500
	// (single-root), header+git <= 520 B (<= 320 B on Claude), meta+docs <= 380 B,
	// and tree receives at least a 600 B floor.
	var gitCap, metaCap int
	if opts.Compact {
		gitCap = max(48, (maxBytes*42)/100)
		metaCap = max(32, (maxBytes*30)/100)
	} else if maxBytes >= budget.DefaultSnapshotMaxBytes {
		if opts.Agent == AgentClaude {
			gitCap = 319
		} else {
			gitCap = 519
		}
		metaCap = 379
	} else {
		if opts.Agent == AgentClaude {
			gitCap = max(48, (maxBytes*24)/100)
		} else {
			gitCap = max(48, (maxBytes*35)/100)
		}
		metaCap = max(32, (maxBytes*25)/100)
	}

	headerGit := formatHeaderGit(primaryDir, gitRes, opts, gitCap)
	metaDocs := formatMetaDocs(codegraphLine, metaRes.langLines, metaRes.toolsLine, metaRes.docsLine, metaCap)

	used := len(headerGit)
	if metaDocs != "" {
		used += 1 + len(metaDocs)
	}
	remaining := maxBytes - used

	// Reserve space for multi-root "also:" summary (when present) without starving tree.
	alsoLine := ""
	if len(alsoItems) > 0 && remaining > 24 {
		alsoCap := 140
		if opts.Compact {
			alsoCap = 80
		}
		maxAlso := min(alsoCap, max(24, remaining/3))
		alsoLine = formatAlsoLine(alsoItems, alsoExtra, maxAlso)
	}

	treeBudget := remaining
	if treeBudget > 0 {
		treeBudget-- // leading '\n' before tree:
	}
	if alsoLine != "" {
		treeBudget -= 1 + len(alsoLine)
	}

	treeSection := ""
	if treeBudget > 0 {
		treeSection = formatTree(treeRes, treeBudget, opts.Compact)
	}

	// If tree used less than its budget and alsoLine was trimmed, try expanding alsoLine.
	if len(alsoItems) > 0 && treeSection != "" {
		actualLeft := maxBytes - used - (1 + len(treeSection)) - 1
		alsoCap := 140
		if opts.Compact {
			alsoCap = 80
		}
		if actualLeft > len(alsoLine) {
			alsoLine = formatAlsoLine(alsoItems, alsoExtra, min(alsoCap, actualLeft))
		}
	}

	var sections []string
	if headerGit != "" {
		sections = append(sections, headerGit)
	}
	if metaDocs != "" {
		sections = append(sections, metaDocs)
	}
	if treeSection != "" {
		sections = append(sections, treeSection)
	}
	if alsoLine != "" {
		sections = append(sections, alsoLine)
	}

	out := strings.TrimSpace(strings.Join(sections, "\n"))
	if out == "" {
		return ""
	}
	if len(out) > maxBytes {
		return budget.TruncateUTF8(out, maxBytes)
	}
	return out
}

func formatMetaDocs(codegraphLine string, langLines []string, toolsLine string, docsLine string, capBytes int) string {
	if capBytes <= 0 {
		return ""
	}

	var lines []string
	used := 0

	addLine := func(line string, limit int) bool {
		if line == "" {
			return false
		}
		sep := 0
		if len(lines) > 0 {
			sep = 1
		}
		avail := limit - used - sep
		if avail < 12 {
			return false
		}
		if len(line) > avail {
			line = trimListLine(line, avail)
			if line == "" {
				return false
			}
		}
		lines = append(lines, line)
		used += sep + len(line)
		return true
	}

	// 1. Always keep codegraph tri-state first.
	addLine(codegraphLine, capBytes)

	// Reserve room for docs: so long toolchain lists cannot push docs: out.
	docsReserve := 0
	if docsLine != "" {
		docsReserve = min(len(docsLine)+1, max(36, capBytes/3))
		if used+docsReserve > capBytes {
			docsReserve = max(0, capBytes-used)
		}
	}
	midLimit := capBytes - docsReserve

	// 2. Toolchain lines + tools line.
	for _, ll := range langLines {
		addLine(ll, midLimit)
	}
	if toolsLine != "" {
		addLine(toolsLine, midLimit)
	}

	// 3. Docs pointer gets whatever remains up to capBytes.
	if docsLine != "" {
		addLine(docsLine, capBytes)
	}

	return strings.Join(lines, "\n")
}

// trimListLine trims a comma/pipe-delimited metadata line cleanly to <= maxBytes,
// closing any unclosed '(' or '[' delimiter when trimming inside a group.
func trimListLine(line string, maxBytes int) string {
	if len(line) <= maxBytes {
		return line
	}
	if maxBytes < 12 {
		return ""
	}
	trimBase := func(limit int) string {
		if limit <= 0 {
			return ""
		}
		cut := budget.SliceUTF8Bytes(line, limit)
		if idx := strings.LastIndex(cut, ", "); idx > maxBytes/3 {
			return strings.TrimRight(cut[:idx], " ,|([")
		}
		if idx := strings.LastIndex(cut, " | "); idx > maxBytes/3 {
			return strings.TrimRight(cut[:idx], " ,|([")
		}
		return strings.TrimRight(cut, " ,|([")
	}

	base := trimBase(maxBytes - 3)
	closers := unclosedDelimiters(base)
	if len(base)+3+len(closers) > maxBytes {
		base = trimBase(maxBytes - 3 - len(closers))
		closers = unclosedDelimiters(base)
	}
	if base == "" {
		return ""
	}
	res := base + "..." + closers
	if len(res) > maxBytes {
		return budget.SliceUTF8Bytes(line, maxBytes-3) + "..."
	}
	return res
}

func unclosedDelimiters(s string) string {
	var stack []byte
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			stack = append(stack, ')')
		case '[':
			stack = append(stack, ']')
		case ')', ']':
			if len(stack) > 0 && stack[len(stack)-1] == s[i] {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if len(stack) == 0 {
		return ""
	}
	for i, j := 0, len(stack)-1; i < j; i, j = i+1, j-1 {
		stack[i], stack[j] = stack[j], stack[i]
	}
	return string(stack)
}

func readSmallFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, maxBytes)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, err
	}
	return buf[:n], nil
}
