package snapshot

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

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
