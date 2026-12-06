package snapshot

import (
	"context"
	"io"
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
	MaxBytes          int
	GitTimeout        time.Duration
	ScanTimeout       time.Duration
	Agent             AgentFormat
	Compact           bool
	PostCompact       bool
	CwdChanged        bool
	IncludeGitDetails bool
	ExportEnv         bool
	NoTree            bool
	SkipAgentTypes    []string
	ProcessCwd        string
	ClaudeEnvFile     string
}

// DefaultOptions returns fast, cache-friendly defaults for SessionStart hooks.
func DefaultOptions() Options {
	return Options{
		MaxBytes:    budget.DefaultSnapshotMaxBytes,
		GitTimeout:  900 * time.Millisecond,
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
		opts.GitTimeout = 900 * time.Millisecond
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

	// Pure-Go .git inspection runs once upfront (~0.1-0.3 ms, 0 spawns) so git,
	// project-meta, and codegraph probes all share gitRoot/worktree/head metadata.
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
		secDone   chan struct{}
	)

	if len(secondaryDirs) > 0 {
		secDone = make(chan struct{})
		go func() {
			defer close(secDone)
			alsoItems, alsoExtra = probeSecondaryRoots(ctx, secondaryDirs, opts.GitTimeout)
		}()
	}
	getAlso := func() ([]string, int) {
		if secDone != nil {
			<-secDone
		}
		return alsoItems, alsoExtra
	}

	// Non-git directories may be multi-repo meta-workspaces (e.g. ~/Projects/bitrina)
	// or large containers (>50 dirs). Handle them in pure Go with 0 git spawns.
	// Standalone Jujutsu (.jj/) repositories flow through the standard pipeline.
	if gMeta == nil && !hasJujutsuDir(primaryDir) {
		if wsOut, ok := tryBuildNonGitWorkspace(primaryDir, getAlso, opts); ok {
			return wsOut
		}
	}

	// Pre-check CodeGraph DB presence (0 spawns) so probeGit skips `git log`
	// whenever commits are omitted (--agent claude / --agent agy / --compact) and no DB exists.
	cgFound, cgMtime, cgMtimeNano, cgMainIndexed := probeCodeGraphDB(primaryDir, gMeta)

	compactTree := opts.Compact || opts.PostCompact

	wg.Add(3)
	go func() {
		defer wg.Done()
		if gMeta == nil {
			return
		}
		gitCtx, cancel := context.WithTimeout(ctx, opts.GitTimeout)
		defer cancel()
		gitRes = probeGit(gitCtx, primaryDir, gMeta, cgFound, opts)
	}()

	go func() {
		defer wg.Done()
		if opts.NoTree {
			return
		}
		scanCtx, cancel := context.WithTimeout(ctx, opts.ScanTimeout)
		defer cancel()
		treeRes = probeTree(scanCtx, primaryDir, compactTree)
	}()

	go func() {
		defer wg.Done()
		metaRes = probeProjectMeta(primaryDir, gitRoot, opts.Agent)
	}()

	wg.Wait()
	if secDone != nil {
		<-secDone
	}

	codegraphLine := formatCodeGraphStatusDetailed(gMeta, cgFound, cgMtime, cgMtimeNano, cgMainIndexed, gitRes.headCommitTime)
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
		claudeDelta := opts.Agent == AgentClaude && !opts.IncludeGitDetails
		if claudeDelta {
			gitCap = 319
		} else {
			gitCap = 519
		}
		if opts.PostCompact {
			if claudeDelta {
				gitCap = 360
			} else {
				gitCap = 640
			}
		}
		metaCap = 379
	} else {
		if opts.Agent == AgentClaude && !opts.IncludeGitDetails {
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

	treeRes = dedupeTreeWithMeta(treeRes, metaDocs)
	if opts.Agent == AgentQwen && len(treeRes.files) > 0 {
		filtered := make([]string, 0, len(treeRes.files))
		for _, f := range treeRes.files {
			if f != "QWEN.md" {
				filtered = append(filtered, f)
			}
		}
		treeRes.files = filtered
	}

	treeSection := ""
	if !opts.NoTree && treeBudget > 0 {
		treeSection = formatTree(treeRes, treeBudget, opts.Compact || opts.PostCompact)
	}

	// If tree used less than its budget (or became empty) and alsoLine was trimmed, try expanding alsoLine.
	if len(alsoItems) > 0 {
		actualLeft := maxBytes - used - 1
		if treeSection != "" {
			actualLeft -= 1 + len(treeSection)
		}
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
			orig := line
			line = trimListLine(line, avail)
			if line == "" || isTruncatedFirstToken(orig, line) {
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
		// If cut landed mid-word right after an open '(' with no completed item inside
		// (e.g. "tools: mise.toml (ca"), step back cleanly before '(' when possible.
		if pIdx := strings.LastIndexByte(cut, '('); pIdx > 0 {
			after := cut[pIdx+1:]
			if !strings.Contains(after, ")") && !strings.Contains(after, ", ") && len(after) < 6 {
				if before := strings.TrimRight(cut[:pIdx], " ,|(["); len(before) >= 8 {
					return before
				}
			}
		}
		return strings.TrimRight(cut, " ,|([")
	}

	limit := maxBytes - 3
	for attempt := 0; attempt < 4; attempt++ {
		if limit <= 0 {
			return ""
		}
		base := trimBase(limit)
		if base == "" {
			return ""
		}
		closers := unclosedDelimiters(base)
		if len(base)+3+len(closers) <= maxBytes {
			return base + "..." + closers
		}
		nextLimit := maxBytes - 3 - len(closers)
		if nextLimit >= limit {
			nextLimit = limit - 1
		}
		limit = nextLimit
	}
	return ""
}

// isTruncatedFirstToken reports whether trimming a "key: value..." line chopped
// through the very first value token (e.g. "tools: Makefil..." or "docs: REA...").
func isTruncatedFirstToken(orig, trimmed string) bool {
	colon := strings.Index(orig, ": ")
	if colon < 0 {
		return false
	}
	valStart := colon + 2
	if !strings.HasPrefix(trimmed, orig[:valStart]) {
		return true
	}
	rest := orig[valStart:]
	tokEnd := strings.IndexAny(rest, " ,([|")
	if tokEnd < 0 {
		tokEnd = len(rest)
	}
	if tokEnd == 0 {
		return false
	}
	trimmedVal := strings.TrimSuffix(trimmed[valStart:], "...")
	if len(trimmedVal) < tokEnd && strings.HasPrefix(rest[:tokEnd], trimmedVal) {
		return tokEnd <= 16 || len(trimmedVal) < 12
	}
	return false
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
	return io.ReadAll(io.LimitReader(f, maxBytes))
}
