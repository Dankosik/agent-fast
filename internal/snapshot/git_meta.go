package snapshot

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	headRef       string
	headDetached  string
	headSHA       string
	headMtime     int64
	headMtimeNano int64
	isUnborn      bool
	baseRef       string
	defaultBranch string
	opState          string
	stashCount       int
	hasJJ            bool
	uninitSubmodules int
	hasLFS           bool
}

func (m *gitMeta) isOnDefaultBranch() bool {
	if m == nil || m.headBranch == "" || m.defaultBranch == "" {
		return false
	}
	return m.headBranch == m.defaultBranch || m.headBranch == m.baseRef
}

func (m *gitMeta) isFeatureBranch() bool {
	if m == nil || m.headBranch == "" || m.isUnborn || m.baseRef == "" {
		return false
	}
	return !m.isOnDefaultBranch()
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
		meta.subpath = sanitizeRepoText(filepath.ToSlash(rel), 80)
	}
	meta.hasJJ = hasJujutsuDir(gitRoot)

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

	headPath := filepath.Join(meta.gitDir, "HEAD")
	if hst, err := os.Stat(headPath); err == nil {
		meta.headMtime = hst.ModTime().Unix()
		meta.headMtimeNano = hst.ModTime().UnixNano()
	}
	meta.headBranch, meta.headRef, meta.headDetached = parseGitHeadFull(headPath)
	meta.headBranch = sanitizeRepoText(meta.headBranch, 64)
	meta.baseRef, meta.defaultBranch, meta.headSHA = resolveRefsPureGo(meta.gitDir, meta.commonGitDir, meta.headRef, meta.headDetached)
	meta.baseRef = sanitizeRepoText(meta.baseRef, 64)
	meta.defaultBranch = sanitizeRepoText(meta.defaultBranch, 64)
	if meta.headBranch != "" && meta.headSHA == "" && !hasReftableStorage(meta.commonGitDir) {
		meta.isUnborn = true
	}
	meta.opState = detectGitOpState(meta.gitDir)
	meta.stashCount = countGitStashes(meta.commonGitDir)
	meta.uninitSubmodules = countUninitializedSubmodules(meta.gitRoot)
	meta.hasLFS = hasGitLFS(meta.gitRoot)
	return meta
}

func countUninitializedSubmodules(gitRoot string) int {
	if gitRoot == "" {
		return 0
	}
	raw, err := readSmallFile(filepath.Join(gitRoot, ".gitmodules"), 32768)
	if err != nil {
		return 0
	}
	absRoot, err := filepath.Abs(gitRoot)
	if err != nil {
		return 0
	}
	absRoot = filepath.Clean(absRoot)
	prefix := absRoot + string(filepath.Separator)

	sc := bufio.NewScanner(bytes.NewReader(raw))
	inSubmodule := false
	seen := make(map[string]struct{})
	uninit := 0
	checked := 0
	const maxCheck = 32

	for sc.Scan() {
		if checked >= maxCheck {
			break
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && strings.HasSuffix(line, "]") {
			inSubmodule = strings.HasPrefix(strings.ToLower(line), "[submodule ")
			continue
		}
		if !inSubmodule {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "path") {
			continue
		}
		subPath := strings.TrimSpace(v)
		subPath = strings.Trim(subPath, `"'`)
		if subPath == "" || filepath.IsAbs(subPath) || strings.Contains(subPath, "\x00") {
			continue
		}
		full := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(subPath)))
		if !strings.HasPrefix(full, prefix) {
			continue
		}
		if _, dup := seen[full]; dup {
			continue
		}
		seen[full] = struct{}{}
		checked++
		if _, err := os.Lstat(filepath.Join(full, ".git")); err != nil {
			uninit++
		}
	}
	return uninit
}

func hasGitLFS(gitRoot string) bool {
	if gitRoot == "" {
		return false
	}
	raw, err := readSmallFile(filepath.Join(gitRoot, ".gitattributes"), 32768)
	if err != nil {
		return false
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if strings.Contains(line, "filter=lfs") {
			return true
		}
	}
	return false
}

func hasJujutsuDir(dir string) bool {
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, ".jj"))
	return err == nil && st.IsDir()
}

func detectGitOpState(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	if st, err := os.Stat(filepath.Join(gitDir, "rebase-merge")); err == nil && st.IsDir() {
		if step := readGitStepProgress(filepath.Join(gitDir, "rebase-merge"), "msgnum", "end"); step != "" {
			return "REBASING " + step
		}
		return "REBASING"
	}
	if st, err := os.Stat(filepath.Join(gitDir, "rebase-apply")); err == nil && st.IsDir() {
		label := "AM"
		if _, err := os.Stat(filepath.Join(gitDir, "rebase-apply", "rebasing")); err == nil {
			label = "REBASING"
		}
		if step := readGitStepProgress(filepath.Join(gitDir, "rebase-apply"), "next", "last"); step != "" {
			return label + " " + step
		}
		return label
	}
	for _, check := range []struct {
		file  string
		label string
	}{
		{"MERGE_HEAD", "MERGING"},
		{"CHERRY_PICK_HEAD", "CHERRY-PICKING"},
		{"REVERT_HEAD", "REVERTING"},
		{"BISECT_LOG", "BISECTING"},
	} {
		if _, err := os.Stat(filepath.Join(gitDir, check.file)); err == nil {
			return check.label
		}
	}
	return ""
}

func readGitStepProgress(dir, curFile, endFile string) string {
	curRaw, err1 := readSmallFile(filepath.Join(dir, curFile), 32)
	endRaw, err2 := readSmallFile(filepath.Join(dir, endFile), 32)
	if err1 != nil || err2 != nil {
		return ""
	}
	cur, err1 := strconv.Atoi(strings.TrimSpace(string(curRaw)))
	end, err2 := strconv.Atoi(strings.TrimSpace(string(endRaw)))
	if err1 != nil || err2 != nil || cur <= 0 || end <= 0 || cur > end {
		return ""
	}
	return strconv.Itoa(cur) + "/" + strconv.Itoa(end)
}

func countGitStashes(commonGitDir string) int {
	if commonGitDir == "" {
		return 0
	}
	if raw, err := readSmallFile(filepath.Join(commonGitDir, "logs", "refs", "stash"), 128*1024); err == nil {
		count := 0
		sc := bufio.NewScanner(bytes.NewReader(raw))
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) != "" {
				count++
			}
		}
		if count > 0 {
			return count
		}
	}
	if st, err := os.Stat(filepath.Join(commonGitDir, "refs", "stash")); err == nil && !st.IsDir() {
		return 1
	}
	return 0
}

func hasReftableStorage(commonGitDir string) bool {
	if commonGitDir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(commonGitDir, "reftable"))
	return err == nil && st.IsDir()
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
	b, _, d := parseGitHeadFull(headPath)
	return b, d
}

func parseGitHeadFull(headPath string) (branch string, fullRef string, detachedShort string) {
	raw, err := readSmallFile(headPath, 512)
	if err != nil {
		return "", "", ""
	}
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, "ref: refs/heads/") {
		ref := strings.TrimPrefix(s, "ref: ")
		return strings.TrimPrefix(s, "ref: refs/heads/"), ref, ""
	}
	if strings.HasPrefix(s, "ref: ") {
		ref := strings.TrimPrefix(s, "ref: ")
		return ref, ref, ""
	}
	if isHexPrefix(s, 7) {
		return "", "", s[:7]
	}
	return "", "", ""
}

func isHexPrefix(s string, minLen int) bool {
	if len(s) < minLen {
		return false
	}
	for i := 0; i < minLen; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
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

const maxDetailedWorktrees = 16

func listGitWorktrees(meta *gitMeta) (list []worktreeInfo, overflow int) {
	if meta == nil || meta.commonGitDir == "" {
		return nil, 0
	}
	commonGitDir := meta.commonGitDir
	currentGitRoot := meta.gitRoot
	wtRootDir := filepath.Join(commonGitDir, "worktrees")
	entries, err := os.ReadDir(wtRootDir)
	if err != nil || len(entries) == 0 {
		return nil, 0
	}

	dirEntries := make([]os.DirEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			dirEntries = append(dirEntries, e)
		}
	}
	if len(dirEntries) == 0 {
		return nil, 0
	}

	cleanCurrent := filepath.Clean(currentGitRoot)
	canonCurrent := canonicalPath(currentGitRoot)
	matchesCurrent := func(p string) bool {
		if p == "" {
			return false
		}
		if filepath.Clean(p) == cleanCurrent {
			return true
		}
		return canonicalPath(p) == canonCurrent
	}

	var mainWT *worktreeInfo
	if filepath.Base(commonGitDir) == ".git" {
		mainPath := filepath.Dir(commonGitDir)
		if st, err := os.Stat(mainPath); err == nil && st.IsDir() {
			mb, md := parseGitHead(filepath.Join(commonGitDir, "HEAD"))
			mainWT = &worktreeInfo{
				name:      sanitizeRepoText(filepath.Base(mainPath), 64),
				path:      mainPath,
				branch:    sanitizeRepoText(formatHeadLabel(mb, md), 64),
				isCurrent: matchesCurrent(mainPath),
				isMain:    true,
			}
		}
	}

	// Fast path for repos with many worktrees (>16): avoid hundreds of gitdir
	// reads, stats, and EvalSymlinks calls by returning current + main + count.
	if len(dirEntries) > maxDetailedWorktrees {
		if mainWT != nil && mainWT.isCurrent {
			return []worktreeInfo{*mainWT}, len(dirEntries)
		}
		cur := worktreeInfo{
			name:      sanitizeRepoText(filepath.Base(currentGitRoot), 64),
			path:      currentGitRoot,
			branch:    sanitizeRepoText(formatHeadLabel(meta.headBranch, meta.headDetached), 64),
			isCurrent: true,
			isMain:    false,
		}
		list = append(list, cur)
		if mainWT != nil {
			list = append(list, *mainWT)
		}
		extra := len(dirEntries) - 1
		if extra < 0 {
			extra = 0
		}
		return list, extra
	}

	if mainWT != nil {
		list = append(list, *mainWT)
	}

	for _, e := range dirEntries {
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
			name:      sanitizeRepoText(filepath.Base(wtPath), 64),
			path:      wtPath,
			branch:    sanitizeRepoText(formatHeadLabel(wb, wd), 64),
			isCurrent: matchesCurrent(wtPath),
			isMain:    false,
		})
	}

	if len(list) <= 1 {
		return nil, 0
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
	return list, 0
}

func isSafeGitRefPath(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "\\") || strings.Contains(ref, "\x00") {
		return false
	}
	for _, seg := range strings.Split(strings.ReplaceAll(ref, "\\", "/"), "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func resolveRefsPureGo(gitDir, commonGitDir, headRef, headDetached string) (baseRef string, defaultBranch string, headSHA string) {
	if commonGitDir == "" {
		return "", "", headDetached
	}

	var packed map[string]string
	packedLoaded := false
	loadedSet := make(map[string]struct{})

	loadPacked := func(extraRefs ...string) {
		wanted := []string{
			"refs/remotes/origin/main",
			"refs/remotes/origin/master",
			"refs/heads/main",
			"refs/heads/master",
		}
		if headRef != "" {
			wanted = append(wanted, headRef)
		}
		wanted = append(wanted, extraRefs...)
		for _, w := range wanted {
			if w != "" {
				loadedSet[w] = struct{}{}
			}
		}
		packed = loadWantedPackedRefs(commonGitDir, wanted)
		packedLoaded = true
	}

	readLooseFile := func(ref string) ([]byte, error) {
		if !isSafeGitRefPath(ref) {
			return nil, os.ErrInvalid
		}
		rel := filepath.FromSlash(ref)
		if raw, err := readSmallFile(filepath.Join(commonGitDir, rel), 256); err == nil {
			return raw, nil
		}
		if gitDir != "" && gitDir != commonGitDir {
			return readSmallFile(filepath.Join(gitDir, rel), 256)
		}
		return nil, os.ErrNotExist
	}

	readLooseRef := func(fullRef string) (sha string, resolvedRef string, ok bool) {
		curRef := fullRef
		for depth := 0; depth < 4; depth++ {
			raw, err := readLooseFile(curRef)
			if err != nil {
				return "", curRef, false
			}
			s := strings.TrimSpace(string(raw))
			if strings.HasPrefix(s, "ref: ") {
				next := strings.TrimSpace(strings.TrimPrefix(s, "ref: "))
				if !isSafeGitRefPath(next) {
					return "", curRef, false
				}
				curRef = next
				continue
			}
			if isHexPrefix(s, 7) {
				return s[:7], curRef, true
			}
			return "", curRef, false
		}
		return "", curRef, false
	}

	resolveRef := func(fullRef string) (sha string, ok bool) {
		if !isSafeGitRefPath(fullRef) {
			return "", false
		}
		s, finalRef, found := readLooseRef(fullRef)
		if found {
			return s, true
		}
		if finalRef == "" {
			finalRef = fullRef
		}
		if !packedLoaded {
			loadPacked(finalRef)
		}
		if s, found := packed[finalRef]; found {
			return s, true
		}
		// Fallback for refs not in the initial packed-refs scan (e.g. custom origin/HEAD or symref target).
		if _, alreadyScanned := loadedSet[finalRef]; !alreadyScanned {
			loadedSet[finalRef] = struct{}{}
			extra := loadWantedPackedRefs(commonGitDir, []string{finalRef})
			if s, found := extra[finalRef]; found {
				if packed == nil {
					packed = extra
				} else {
					packed[finalRef] = s
				}
				return s, true
			}
		}
		return "", false
	}

	// Resolve HEAD short SHA in pure Go (0 subprocess spawns).
	if headDetached != "" {
		headSHA = headDetached
	} else if headRef != "" {
		if s, ok := resolveRef(headRef); ok {
			headSHA = s
		}
	}

	// 1. Prefer <commonGitDir>/refs/remotes/origin/HEAD symref.
	if raw, err := readSmallFile(filepath.Join(commonGitDir, "refs", "remotes", "origin", "HEAD"), 512); err == nil {
		s := strings.TrimSpace(string(raw))
		if strings.HasPrefix(s, "ref: refs/remotes/") {
			targetFull := strings.TrimPrefix(s, "ref: ")
			shortRef := strings.TrimPrefix(targetFull, "refs/remotes/")
			if shortRef != "" {
				if _, ok := resolveRef(targetFull); ok {
					defBranch := shortRef
					if idx := strings.IndexByte(shortRef, '/'); idx >= 0 {
						defBranch = shortRef[idx+1:]
					}
					return shortRef, defBranch, headSHA
				}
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
		if _, ok := resolveRef(c.fullRef); ok {
			return c.shortRef, c.defaultBranch, headSHA
		}
	}
	return "", "", headSHA
}

func loadWantedPackedRefs(commonGitDir string, wanted []string) map[string]string {
	found := make(map[string]string)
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
		if len(fields) >= 2 && isHexPrefix(fields[0], 7) {
			if _, ok := wantSet[fields[1]]; ok {
				found[fields[1]] = fields[0][:7]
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
