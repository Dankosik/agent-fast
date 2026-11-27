package snapshot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

var hardenedGitArgs = []string{
	"--no-optional-locks",
	"-c", "core.fsmonitor=false",
	"-c", "core.quotePath=false",
	"-c", "gpg.program=false",
	"-c", "gpg.openpgp.program=false",
	"-c", "gpg.ssh.program=false",
	"-c", "gpg.x509.program=false",
	"--no-pager",
}

var (
	makeTargetRe  = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]*)\s*:(?:[^=]|$)`)
	aheadRe       = regexp.MustCompile(`ahead (\d+)`)
	behindRe      = regexp.MustCompile(`behind (\d+)`)
	diffFilesRe   = regexp.MustCompile(`(\d+)\s+files?\s+changed`)
	diffInsRe     = regexp.MustCompile(`(\d+)\s+insertions?\(\+\)`)
	diffDelRe     = regexp.MustCompile(`(\d+)\s+deletions?\(-\)`)
	cargoMemberRe = regexp.MustCompile(`"([^"]+)"|'([^']+)'`)
)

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

	if home, err := os.UserHomeDir(); err == nil && home != "" {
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

// ---------------------------------------------------------------------------
// Pure-Go .git inspection (0 subprocess spawns)
// ---------------------------------------------------------------------------

type worktreeInfo struct {
	name      string
	path      string
	branch    string
	isCurrent bool
	isMain    bool
}

type gitMeta struct {
	gitRoot       string
	subpath       string
	gitDir        string
	commonGitDir  string
	mainWorktree  string
	isWorktree    bool
	headBranch    string
	headDetached  string
	baseRef       string
	defaultBranch string
	worktrees     []worktreeInfo
}

func (m *gitMeta) isOnDefaultBranch() bool {
	if m == nil || m.headBranch == "" || m.defaultBranch == "" {
		return false
	}
	return m.headBranch == m.defaultBranch || m.headBranch == m.baseRef
}

func findGitRoot(dir string) string {
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func inspectGitMeta(absDir string) *gitMeta {
	gitRoot := findGitRoot(absDir)
	if gitRoot == "" {
		return nil
	}

	meta := &gitMeta{
		gitRoot: gitRoot,
	}
	if rel, err := filepath.Rel(gitRoot, absDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		meta.subpath = filepath.ToSlash(rel)
	}

	dotGit := filepath.Join(gitRoot, ".git")
	st, err := os.Stat(dotGit)
	if err != nil {
		return meta
	}

	if st.IsDir() {
		meta.gitDir = dotGit
		meta.commonGitDir = dotGit
	} else {
		raw, err := readSmallFile(dotGit, 4096)
		if err != nil {
			return meta
		}
		gitDir := parseGitDirFile(string(raw), gitRoot)
		if gitDir == "" {
			return meta
		}
		meta.gitDir = gitDir
		if cdRaw, err := readSmallFile(filepath.Join(gitDir, "commondir"), 4096); err == nil {
			cd := strings.TrimSpace(string(cdRaw))
			if cd != "" {
				if !filepath.IsAbs(cd) {
					cd = filepath.Join(gitDir, cd)
				}
				meta.commonGitDir = filepath.Clean(cd)
				meta.isWorktree = true
				if filepath.Base(meta.commonGitDir) == ".git" {
					meta.mainWorktree = filepath.Dir(meta.commonGitDir)
				}
			}
		}
		if meta.commonGitDir == "" {
			meta.commonGitDir = gitDir
		}
	}

	meta.headBranch, meta.headDetached = parseGitHead(filepath.Join(meta.gitDir, "HEAD"))
	meta.baseRef, meta.defaultBranch = resolveDefaultBaseRef(meta.commonGitDir)
	meta.worktrees = listGitWorktrees(meta.commonGitDir, meta.gitRoot)
	return meta
}

func parseGitDirFile(content, baseDir string) string {
	sc := bufio.NewScanner(strings.NewReader(content))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "gitdir:") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if p == "" {
				return ""
			}
			if !filepath.IsAbs(p) {
				p = filepath.Join(baseDir, p)
			}
			return filepath.Clean(p)
		}
	}
	return ""
}

func parseGitHead(headPath string) (branch string, detachedShort string) {
	raw, err := readSmallFile(headPath, 512)
	if err != nil {
		return "", ""
	}
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, "ref: refs/heads/") {
		return strings.TrimPrefix(s, "ref: refs/heads/"), ""
	}
	if strings.HasPrefix(s, "ref: ") {
		return strings.TrimPrefix(s, "ref: "), ""
	}
	if len(s) >= 7 {
		return "", s[:7]
	}
	return "", ""
}

func formatHeadLabel(branch, detached string) string {
	if branch != "" {
		return branch
	}
	if detached != "" {
		return "@" + detached
	}
	return "detached"
}

func listGitWorktrees(commonGitDir, currentGitRoot string) []worktreeInfo {
	if commonGitDir == "" {
		return nil
	}
	wtRootDir := filepath.Join(commonGitDir, "worktrees")
	entries, err := os.ReadDir(wtRootDir)
	if err != nil || len(entries) == 0 {
		return nil
	}

	var list []worktreeInfo
	if filepath.Base(commonGitDir) == ".git" {
		mainPath := filepath.Dir(commonGitDir)
		if st, err := os.Stat(mainPath); err == nil && st.IsDir() {
			mb, md := parseGitHead(filepath.Join(commonGitDir, "HEAD"))
			list = append(list, worktreeInfo{
				name:      filepath.Base(mainPath),
				path:      mainPath,
				branch:    formatHeadLabel(mb, md),
				isCurrent: samePath(mainPath, currentGitRoot),
				isMain:    true,
			})
		}
	}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		metaDir := filepath.Join(wtRootDir, e.Name())
		gdRaw, err := readSmallFile(filepath.Join(metaDir, "gitdir"), 4096)
		if err != nil {
			continue
		}
		gd := strings.TrimSpace(string(gdRaw))
		if gd == "" {
			continue
		}
		if !filepath.IsAbs(gd) {
			gd = filepath.Join(metaDir, gd)
		}
		wtPath := filepath.Dir(filepath.Clean(gd))
		if st, err := os.Stat(wtPath); err != nil || !st.IsDir() {
			continue
		}
		wb, wd := parseGitHead(filepath.Join(metaDir, "HEAD"))
		list = append(list, worktreeInfo{
			name:      filepath.Base(wtPath),
			path:      wtPath,
			branch:    formatHeadLabel(wb, wd),
			isCurrent: samePath(wtPath, currentGitRoot),
			isMain:    false,
		})
	}

	if len(list) <= 1 {
		return nil
	}

	// Deterministic ordering: current worktree first, main worktree second, then by name/path.
	sort.Slice(list, func(i, j int) bool {
		if list[i].isCurrent != list[j].isCurrent {
			return list[i].isCurrent
		}
		if list[i].isMain != list[j].isMain {
			return list[i].isMain
		}
		if list[i].name != list[j].name {
			return list[i].name < list[j].name
		}
		return list[i].path < list[j].path
	})
	return list
}

func resolveDefaultBaseRef(commonGitDir string) (baseRef string, defaultBranch string) {
	if commonGitDir == "" {
		return "", ""
	}

	var packed map[string]struct{}
	packedLoaded := false
	hasRef := func(fullRef string) bool {
		if st, err := os.Stat(filepath.Join(commonGitDir, filepath.FromSlash(fullRef))); err == nil && !st.IsDir() {
			return true
		}
		if !packedLoaded {
			packed = loadWantedPackedRefs(commonGitDir, []string{
				fullRef,
				"refs/remotes/origin/main",
				"refs/remotes/origin/master",
				"refs/heads/main",
				"refs/heads/master",
			})
			packedLoaded = true
		}
		if _, ok := packed[fullRef]; ok {
			return true
		}
		// In case fullRef wasn't in the initial wanted list (custom origin/HEAD target).
		if fullRef != "refs/remotes/origin/main" && fullRef != "refs/remotes/origin/master" &&
			fullRef != "refs/heads/main" && fullRef != "refs/heads/master" {
			extra := loadWantedPackedRefs(commonGitDir, []string{fullRef})
			_, ok := extra[fullRef]
			return ok
		}
		return false
	}

	// 1. Prefer <commonGitDir>/refs/remotes/origin/HEAD symref.
	if raw, err := readSmallFile(filepath.Join(commonGitDir, "refs", "remotes", "origin", "HEAD"), 512); err == nil {
		s := strings.TrimSpace(string(raw))
		if strings.HasPrefix(s, "ref: refs/remotes/") {
			targetFull := strings.TrimPrefix(s, "ref: ")
			shortRef := strings.TrimPrefix(targetFull, "refs/remotes/")
			if shortRef != "" && hasRef(targetFull) {
				defBranch := shortRef
				if idx := strings.IndexByte(shortRef, '/'); idx >= 0 {
					defBranch = shortRef[idx+1:]
				}
				return shortRef, defBranch
			}
		}
	}

	// 2. Fallback order: origin/main -> origin/master -> main -> master.
	candidates := []struct {
		fullRef       string
		shortRef      string
		defaultBranch string
	}{
		{"refs/remotes/origin/main", "origin/main", "main"},
		{"refs/remotes/origin/master", "origin/master", "master"},
		{"refs/heads/main", "main", "main"},
		{"refs/heads/master", "master", "master"},
	}
	for _, c := range candidates {
		if hasRef(c.fullRef) {
			return c.shortRef, c.defaultBranch
		}
	}
	return "", ""
}

func loadWantedPackedRefs(commonGitDir string, wanted []string) map[string]struct{} {
	found := make(map[string]struct{})
	f, err := os.Open(filepath.Join(commonGitDir, "packed-refs"))
	if err != nil {
		return found
	}
	defer f.Close()

	wantSet := make(map[string]struct{}, len(wanted))
	for _, w := range wanted {
		if w != "" {
			wantSet[w] = struct{}{}
		}
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if _, ok := wantSet[fields[1]]; ok {
				found[fields[1]] = struct{}{}
				if len(found) == len(wantSet) {
					break
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return found
	}
	return found
}

// ---------------------------------------------------------------------------
// Git subprocess probing (parallel; 0 extra spawns on default branch)
// ---------------------------------------------------------------------------

type commitEntry struct {
	sha     string
	subject string
}

type gitProbeResult struct {
	meta           *gitMeta
	statusOK       bool
	branch         string
	upstreamAhead  int
	upstreamBehind int
	upstreamGone   bool
	headSHA        string
	headCommitTime int64
	dirty          []string
	commits        []commitEntry
	hasBaseDiff    bool
	baseAhead      int
	baseBehind     int
	diffFiles      int
	diffIns        int
	diffDel        int
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := make([]string, 0, len(hardenedGitArgs)+len(args))
	fullArgs = append(fullArgs, hardenedGitArgs...)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"LC_ALL=C",
	)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

func probeGit(ctx context.Context, dir string, meta *gitMeta, opts Options) gitProbeResult {
	res := gitProbeResult{meta: meta}
	if meta == nil {
		return res
	}

	needCommits := !opts.Compact && opts.Agent != AgentClaude
	wantBaseDiff := !meta.isOnDefaultBranch() && meta.baseRef != ""

	var (
		wg         sync.WaitGroup
		statusOut  string
		statusErr  error
		logOut     string
		revListOut string
		revListErr error
		shortStat  string
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		statusOut, statusErr = runGit(ctx, dir, "status", "--porcelain=v1", "-b", "--untracked-files=normal", "--", ".")
	}()
	go func() {
		defer wg.Done()
		if needCommits {
			logOut, _ = runGit(ctx, dir, "log", "-n", "2", "--format=%h %ct %s")
		} else {
			logOut, _ = runGit(ctx, dir, "log", "-n", "1", "--format=%h %ct")
		}
	}()

	var diffCancel context.CancelFunc
	if wantBaseDiff {
		diffTimeout := 250 * time.Millisecond
		if opts.GitTimeout > 600*time.Millisecond {
			diffTimeout = opts.GitTimeout / 2
		}
		var diffCtx context.Context
		diffCtx, diffCancel = context.WithTimeout(ctx, diffTimeout)
		revRange := meta.baseRef + "...HEAD"
		wg.Add(2)
		go func() {
			defer wg.Done()
			revListOut, revListErr = runGit(diffCtx, dir, "rev-list", "--left-right", "--count", revRange)
		}()
		go func() {
			defer wg.Done()
			shortStat, _ = runGit(diffCtx, dir, "diff", "--no-ext-diff", "--shortstat", revRange)
		}()
	}

	wg.Wait()
	if diffCancel != nil {
		diffCancel()
	}

	if statusErr == nil && statusOut != "" {
		res.statusOK = true
		lines := strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n")
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") {
				res.branch, res.upstreamAhead, res.upstreamBehind, res.upstreamGone = parseStatusBranch(line[3:])
				continue
			}
			if strings.TrimSpace(line) != "" {
				res.dirty = append(res.dirty, formatDirtyEntry(line))
			}
		}
	}

	if logTrimmed := strings.TrimSpace(logOut); logTrimmed != "" {
		for idx, line := range strings.Split(logTrimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, " ", 3)
			if len(parts) < 2 {
				continue
			}
			sha := parts[0]
			ts, _ := strconv.ParseInt(parts[1], 10, 64)
			if idx == 0 {
				res.headSHA = sha
				res.headCommitTime = ts
			}
			if needCommits && len(parts) == 3 {
				res.commits = append(res.commits, commitEntry{
					sha:     sha,
					subject: strings.TrimSpace(parts[2]),
				})
			}
		}
	}

	if wantBaseDiff && revListErr == nil {
		fields := strings.Fields(strings.TrimSpace(revListOut))
		if len(fields) == 2 {
			behind, errL := strconv.Atoi(fields[0])
			ahead, errR := strconv.Atoi(fields[1])
			if errL == nil && errR == nil {
				res.hasBaseDiff = true
				res.baseBehind = behind
				res.baseAhead = ahead
				res.diffFiles, res.diffIns, res.diffDel = parseDiffShortstat(shortStat)
			}
		}
	}

	return res
}

func parseStatusBranch(body string) (branch string, ahead int, behind int, gone bool) {
	body = strings.TrimSpace(body)
	for _, prefix := range []string{"No commits yet on ", "Initial commit on "} {
		if strings.HasPrefix(body, prefix) {
			rest := strings.TrimPrefix(body, prefix)
			if i := strings.Index(rest, "..."); i >= 0 {
				rest = rest[:i]
			}
			return strings.TrimSpace(rest) + " (unborn)", 0, 0, false
		}
	}
	if strings.HasPrefix(body, "HEAD (no branch)") {
		return "HEAD (detached)", 0, 0, false
	}

	if lb := strings.LastIndex(body, " ["); lb >= 0 && strings.HasSuffix(body, "]") {
		bracket := body[lb+2 : len(body)-1]
		body = body[:lb]
		if m := aheadRe.FindStringSubmatch(bracket); len(m) == 2 {
			ahead, _ = strconv.Atoi(m[1])
		}
		if m := behindRe.FindStringSubmatch(bracket); len(m) == 2 {
			behind, _ = strconv.Atoi(m[1])
		}
		if strings.Contains(bracket, "gone") {
			gone = true
		}
	}
	if i := strings.Index(body, "..."); i >= 0 {
		body = body[:i]
	}
	return strings.TrimSpace(body), ahead, behind, gone
}

func formatDirtyEntry(line string) string {
	if len(line) < 4 {
		return strings.TrimSpace(line)
	}
	xy := strings.TrimSpace(line[:2])
	path := strings.TrimSpace(line[3:])
	if xy == "" {
		return path
	}
	return xy + " " + path
}

func parseDiffShortstat(raw string) (files, ins, del int) {
	if m := diffFilesRe.FindStringSubmatch(raw); len(m) == 2 {
		files, _ = strconv.Atoi(m[1])
	}
	if m := diffInsRe.FindStringSubmatch(raw); len(m) == 2 {
		ins, _ = strconv.Atoi(m[1])
	}
	if m := diffDelRe.FindStringSubmatch(raw); len(m) == 2 {
		del, _ = strconv.Atoi(m[1])
	}
	return files, ins, del
}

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

// ---------------------------------------------------------------------------
// Explicit CodeGraph tri-state + worktree fallback (0 subprocesses)
// ---------------------------------------------------------------------------

func probeCodeGraph(absDir string, meta *gitMeta, headCommitTime int64) string {
	found, dbMtime := findCodeGraphDB(absDir)
	if !found && meta != nil && meta.gitRoot != "" && !samePath(absDir, meta.gitRoot) {
		found, dbMtime = findCodeGraphDB(meta.gitRoot)
	}
	if found {
		if headCommitTime == 0 || dbMtime >= headCommitTime {
			return "codegraph: ready (use codegraph_explore or 'codegraph explore')"
		}
		return "codegraph: stale (run 'codegraph sync' or use rg)"
	}

	if meta != nil && meta.isWorktree && meta.mainWorktree != "" && !samePath(meta.mainWorktree, meta.gitRoot) {
		if mainFound, _ := findCodeGraphDB(meta.mainWorktree); mainFound {
			return "codegraph: none in worktree (main repo indexed)"
		}
	}
	return "codegraph: none"
}

func findCodeGraphDB(root string) (bool, int64) {
	for _, sub := range []string{".codegraph", ".codegraph-wsl"} {
		cgDir := filepath.Join(root, sub)
		entries, err := os.ReadDir(cgDir)
		if err != nil {
			continue
		}
		found := false
		var maxMtime int64
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !isCodeGraphDBName(name) {
				continue
			}
			info, err := e.Info()
			if err != nil || info.IsDir() || info.Size() <= 0 {
				continue
			}
			found = true
			if mt := info.ModTime().Unix(); mt > maxMtime {
				maxMtime = mt
			}
			// Account for SQLite WAL writes when a sibling -wal file is non-empty and newer.
			if walInfo, err := os.Stat(filepath.Join(cgDir, name+"-wal")); err == nil && !walInfo.IsDir() && walInfo.Size() > 0 {
				if mt := walInfo.ModTime().Unix(); mt > maxMtime {
					maxMtime = mt
				}
			}
		}
		if found {
			return true, maxMtime
		}
	}
	return false, 0
}

func isCodeGraphDBName(name string) bool {
	lo := strings.ToLower(name)
	for _, ignoreSuffix := range []string{".log", ".lock", ".tmp", ".txt", ".json", "-wal", "-shm", "-journal"} {
		if strings.HasSuffix(lo, ignoreSuffix) {
			return false
		}
	}
	if strings.HasSuffix(lo, ".db") {
		return true
	}
	if strings.Contains(lo, ".sqlite") {
		return true
	}
	if strings.HasPrefix(lo, "graph") {
		return true
	}
	return false
}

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
				mod = strings.TrimSpace(strings.TrimPrefix(line, "module "))
			} else if strings.HasPrefix(line, "go ") && goVer == "" {
				goVer = strings.TrimSpace(strings.TrimPrefix(line, "go "))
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

	// 2. Rust (Cargo.toml + [workspace].members up to 6 entries)
	if raw, _, err := readFirstSmallFile(searchDirs, "Cargo.toml", 8192); err == nil {
		isWS, members := parseCargoWorkspaceMembers(string(raw))
		if isWS {
			if len(members) > 0 {
				extra := ""
				if len(members) > 6 {
					extra = fmt.Sprintf(", +%d", len(members)-6)
					members = members[:6]
				}
				res.langLines = append(res.langLines, fmt.Sprintf("rust: cargo workspace [%s%s]", strings.Join(members, ", "), extra))
			} else {
				res.langLines = append(res.langLines, "rust: cargo workspace")
			}
		} else {
			res.langLines = append(res.langLines, "rust: cargo crate")
		}
	}

	// 3. Node (package.json + lockfile/packageManager + workspace)
	if nodeLine := probeNodeMeta(searchDirs); nodeLine != "" {
		res.langLines = append(res.langLines, nodeLine)
	}

	// 4. Python (pyproject.toml)
	if _, ok := findFirstRegularFile(searchDirs, "pyproject.toml"); ok {
		res.langLines = append(res.langLines, "python: pyproject.toml")
	}

	// 5. Tools (go.work, mise.toml, justfile, Taskfile.yml, Makefile targets, CI workflows)
	res.toolsLine = probeToolsMeta(searchDirs)

	// 6. 1-line docs pointer
	res.docsLine = probeDocsMeta(searchDirs, agent)

	return res
}

func parseCargoWorkspaceMembers(text string) (isWorkspace bool, members []string) {
	sc := bufio.NewScanner(strings.NewReader(text))
	inWorkspace := false
	collectingMembers := false
	var buf strings.Builder

	for sc.Scan() {
		line := stripTOMLComment(sc.Text())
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
			if sec == "workspace" {
				isWorkspace = true
				inWorkspace = true
			} else {
				if strings.HasPrefix(sec, "workspace.") {
					isWorkspace = true
				}
				inWorkspace = false
			}
			continue
		}

		if inWorkspace && strings.HasPrefix(trimmed, "members") {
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
				members = append(members, val)
			}
		}
	}
	return isWorkspace, members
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
	raw, _, pkgErr := readFirstSmallFile(searchDirs, "package.json", 32768)
	_, hasPnpmWS := findFirstRegularFile(searchDirs, "pnpm-workspace.yaml")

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

	isWS := hasPnpmWS
	if !isWS {
		ws := bytes.TrimSpace(pkg.Workspaces)
		if len(ws) > 0 && !bytes.Equal(ws, []byte("null")) && !bytes.Equal(ws, []byte("[]")) && !bytes.Equal(ws, []byte("{}")) {
			isWS = true
		}
	}

	pmLabel := pm
	if isWS {
		pmLabel += " (workspace)"
	}

	if len(pkg.Scripts) > 0 {
		names := make([]string, 0, len(pkg.Scripts))
		for k := range pkg.Scripts {
			names = append(names, k)
		}
		sort.Strings(names)
		extra := ""
		if len(names) > 8 {
			extra = fmt.Sprintf(", +%d", len(names)-8)
			names = names[:8]
		}
		return fmt.Sprintf("node: %s | scripts: %s%s", pmLabel, strings.Join(names, ", "), extra)
	}
	return fmt.Sprintf("node: %s", pmLabel)
}

func probeToolsMeta(searchDirs []string) string {
	var items []string

	if fileExistsInDirs(searchDirs, "go.work") {
		items = append(items, "go.work")
	}
	if fileExistsInDirs(searchDirs, "mise.toml") {
		items = append(items, "mise.toml")
	} else if fileExistsInDirs(searchDirs, ".mise.toml") {
		items = append(items, ".mise.toml")
	}
	if fileExistsInDirs(searchDirs, "justfile") || fileExistsInDirs(searchDirs, "Justfile") || fileExistsInDirs(searchDirs, ".justfile") {
		items = append(items, "justfile")
	}
	if fileExistsInDirs(searchDirs, "Taskfile.yml") {
		items = append(items, "Taskfile.yml")
	} else if fileExistsInDirs(searchDirs, "Taskfile.yaml") {
		items = append(items, "Taskfile.yaml")
	}

	if raw, _, err := readFirstSmallFile(searchDirs, "Makefile", 16384); err == nil {
		targets := parseMakeTargets(raw, 8)
		if len(targets) > 0 {
			items = append(items, fmt.Sprintf("Makefile (%s)", strings.Join(targets, ", ")))
		} else {
			items = append(items, "Makefile")
		}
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

func parseMakeTargets(raw []byte, maxTargets int) []string {
	var targets []string
	seen := make(map[string]struct{})
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		m := makeTargetRe.FindStringSubmatch(sc.Text())
		if len(m) < 2 {
			continue
		}
		t := m[1]
		if strings.HasPrefix(t, ".") {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		targets = append(targets, t)
		if len(targets) >= maxTargets {
			break
		}
	}
	return targets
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

	if fileExistsInDirs(searchDirs, "README.md") {
		items = append(items, "README.md")
	}
	if agent != AgentClaude {
		if fileExistsInDirs(searchDirs, "AGENTS.md") {
			items = append(items, "AGENTS.md")
		}
		if fileExistsInDirs(searchDirs, "CLAUDE.md") {
			items = append(items, "CLAUDE.md")
		}
	}

	docDirs := []struct {
		parts []string
		label string
	}{
		{[]string{"docs"}, "docs/"},
		{[]string{"plans"}, "plans/"},
		{[]string{"specs"}, "specs/"},
		{[]string{".agents", "skills"}, ".agents/skills/"},
	}
	for _, dd := range docDirs {
		if n := countDirItems(searchDirs, dd.parts...); n > 0 {
			items = append(items, fmt.Sprintf("%s (%d)", dd.label, n))
		}
	}

	if len(items) == 0 {
		return ""
	}
	return "docs: " + strings.Join(items, ", ")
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

// ---------------------------------------------------------------------------
// Multi-root secondary workspace summaries
// ---------------------------------------------------------------------------

func probeSecondaryRoots(ctx context.Context, dirs []string, gitTimeout time.Duration) ([]string, int) {
	const maxSecondary = 3
	limit := min(maxSecondary, len(dirs))
	extra := len(dirs) - limit

	subTimeout := min(gitTimeout, 300*time.Millisecond)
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
	name := filepath.Base(dir)
	meta := inspectGitMeta(dir)
	if meta == nil {
		return name
	}

	subCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	statusOut, err := runGit(subCtx, dir, "status", "--porcelain=v1", "-b", "--untracked-files=normal", "--", ".")
	if err != nil || statusOut == "" {
		br := formatHeadLabel(meta.headBranch, meta.headDetached)
		return fmt.Sprintf("%s (%s)", name, br)
	}

	branch := ""
	dirtyCount := 0
	for _, line := range strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n") {
		if strings.HasPrefix(line, "## ") {
			branch, _, _, _ = parseStatusBranch(line[3:])
			continue
		}
		if strings.TrimSpace(line) != "" {
			dirtyCount++
		}
	}
	if branch == "" {
		branch = formatHeadLabel(meta.headBranch, meta.headDetached)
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

// ---------------------------------------------------------------------------
// File reading helpers
// ---------------------------------------------------------------------------

func fileExistsInDirs(dirs []string, name string) bool {
	_, ok := findFirstRegularFile(dirs, name)
	return ok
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
