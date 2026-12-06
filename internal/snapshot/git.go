package snapshot

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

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
	aheadRe     = regexp.MustCompile(`ahead (\d+)`)
	behindRe    = regexp.MustCompile(`behind (\d+)`)
	diffFilesRe = regexp.MustCompile(`(\d+)\s+files?\s+changed`)
	diffInsRe   = regexp.MustCompile(`(\d+)\s+insertions?\(\+\)`)
	diffDelRe   = regexp.MustCompile(`(\d+)\s+deletions?\(-\)`)
)

// ---------------------------------------------------------------------------
// Git subprocess probing (parallel; 0 extra spawns on default branch)
// ---------------------------------------------------------------------------

type commitEntry struct {
	sha     string
	subject string
}

type gitProbeResult struct {
	meta             *gitMeta
	statusOK         bool
	statusTimedOut   bool
	branch           string
	upstreamAhead    int
	upstreamBehind   int
	upstreamGone     bool
	headSHA          string
	headCommitTime   int64
	conflictCount    int
	dirty            []string
	commits          []commitEntry
	worktrees        []worktreeInfo
	worktreeOverflow int
	hasBaseDiff      bool
	baseAhead        int
	baseBehind       int
	diffFiles        int
	diffIns          int
	diffDel          int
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

func probeGit(ctx context.Context, dir string, meta *gitMeta, hasCodeGraphDB bool, opts Options) gitProbeResult {
	res := gitProbeResult{meta: meta}
	if meta == nil {
		return res
	}
	res.headSHA = meta.headSHA

	needStatus := opts.Agent != AgentClaude || opts.IncludeGitDetails
	needCommits := !opts.Compact && ((opts.Agent != AgentClaude && opts.Agent != AgentAgy) || opts.IncludeGitDetails)
	needLog := needCommits || (hasCodeGraphDB && !meta.isUnborn)
	wantBaseDiff := meta.isFeatureBranch()
	wantShortStat := wantBaseDiff && !opts.Compact

	var (
		wg         sync.WaitGroup
		statusOut  string
		statusErr  error
		logOut     string
		revListOut string
		revListErr error
		shortStat  string
	)

	wg.Add(1)
	go func() {
		defer wg.Done()
		res.worktrees, res.worktreeOverflow = listGitWorktrees(meta)
	}()

	if needStatus {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statusOut, statusErr = runGit(ctx, dir, "status", "--porcelain=v1", "-b", "--untracked-files=normal")
		}()
	}

	if needLog {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if needCommits {
				logOut, _ = runGit(ctx, dir, "log", "-n", "6", "--format=%h%x1f%ct%x1f%p%x1f%s")
			} else {
				logOut, _ = runGit(ctx, dir, "log", "-n", "1", "--format=%h %ct")
			}
		}()
	}

	var diffCancel context.CancelFunc
	if wantBaseDiff {
		diffTimeout := 400 * time.Millisecond
		if opts.GitTimeout > 800*time.Millisecond {
			diffTimeout = opts.GitTimeout / 2
		}
		if opts.GitTimeout > 0 && diffTimeout > opts.GitTimeout {
			diffTimeout = opts.GitTimeout
		}
		var diffCtx context.Context
		diffCtx, diffCancel = context.WithTimeout(ctx, diffTimeout)
		revRange := meta.baseRef + "...HEAD"
		wg.Add(1)
		go func() {
			defer wg.Done()
			revListOut, revListErr = runGit(diffCtx, dir, "rev-list", "--left-right", "--count", revRange)
		}()
		if wantShortStat {
			wg.Add(1)
			go func() {
				defer wg.Done()
				shortStat, _ = runGit(diffCtx, dir, "diff", "--no-ext-diff", "--shortstat", revRange)
			}()
		}
	}

	wg.Wait()
	if diffCancel != nil {
		diffCancel()
	}

	if needStatus && statusErr != nil && (errors.Is(statusErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		res.statusTimedOut = true
	}
	if needStatus && statusErr == nil && statusOut != "" {
		res.statusOK = true
		lines := strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n")
		var conflicts []string
		var tracked []string
		var untracked []string
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") {
				res.branch, res.upstreamAhead, res.upstreamBehind, res.upstreamGone = parseStatusBranch(line[3:])
				res.branch = sanitizeRepoText(res.branch, 64)
				continue
			}
			if strings.TrimSpace(line) != "" {
				entry := formatDirtyEntry(line)
				if isConflictPorcelainLine(line) {
					conflicts = append(conflicts, entry)
				} else if strings.HasPrefix(line, "??") {
					untracked = append(untracked, entry)
				} else {
					tracked = append(tracked, entry)
				}
			}
		}
		res.conflictCount = len(conflicts)
		// Always prioritize conflicts, then tracked edits (M/A/D/R), then untracked files.
		res.dirty = make([]string, 0, len(conflicts)+len(tracked)+len(untracked))
		res.dirty = append(res.dirty, conflicts...)
		res.dirty = append(res.dirty, tracked...)
		res.dirty = append(res.dirty, untracked...)
	}

	if res.branch == "" {
		if meta.headBranch != "" {
			if meta.isUnborn {
				res.branch = meta.headBranch + " (unborn)"
			} else {
				res.branch = meta.headBranch
			}
		} else if meta.headDetached != "" {
			res.branch = "HEAD (detached)"
		}
	}

	if logTrimmed := strings.TrimRight(logOut, "\r\n"); logTrimmed != "" {
		var rawCommits []commitEntry
		var filteredCommits []commitEntry
		gotHead := false
		for _, rawLine := range strings.Split(logTrimmed, "\n") {
			line := strings.TrimRight(rawLine, "\r")
			if strings.TrimSpace(line) == "" {
				continue
			}
			if !needCommits {
				fields := strings.Fields(line)
				if len(fields) < 2 {
					continue
				}
				if !gotHead {
					res.headSHA = fields[0]
					res.headCommitTime, _ = strconv.ParseInt(fields[1], 10, 64)
					gotHead = true
				}
				continue
			}

			parts := strings.SplitN(line, "\x1f", 4)
			if len(parts) < 4 {
				continue
			}
			sha := sanitizeRepoText(parts[0], 16)
			ts, _ := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			parents := strings.TrimSpace(parts[2])
			subject := sanitizeRepoText(parts[3], 96)
			if !gotHead {
				res.headSHA = sha
				res.headCommitTime = ts
				gotHead = true
			}

			entry := commitEntry{sha: sha, subject: subject}
			if len(rawCommits) < 2 {
				rawCommits = append(rawCommits, entry)
			}
			isMerge := strings.Contains(parents, " ")
			if !(isMerge && isBoilerplateMergeSubject(subject)) && len(filteredCommits) < 2 {
				filteredCommits = append(filteredCommits, entry)
			}
		}
		if len(filteredCommits) > 0 {
			res.commits = filteredCommits
		} else {
			res.commits = rawCommits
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

func isConflictPorcelainLine(line string) bool {
	if len(line) < 2 {
		return false
	}
	switch line[:2] {
	case "UU", "AA", "DD", "AU", "UA", "DU", "UD":
		return true
	default:
		return false
	}
}

func formatDirtyEntry(line string) string {
	if len(line) < 4 {
		return sanitizeRepoText(line, 120)
	}
	xy := sanitizeRepoText(line[:2], 4)
	rawPath := strings.TrimSpace(line[3:])
	var path string
	if arrow := strings.Index(rawPath, " -> "); arrow >= 0 {
		left := sanitizeRepoText(rawPath[:arrow], 80)
		right := sanitizeRepoText(rawPath[arrow+4:], 80)
		if left != "" && right != "" {
			path = left + " -> " + right
		} else {
			path = sanitizeRepoText(rawPath, 120)
		}
	} else {
		path = sanitizeRepoText(rawPath, 120)
	}
	if xy == "" {
		return path
	}
	if path == "" {
		return xy
	}
	return xy + " " + path
}

func isBoilerplateMergeSubject(subject string) bool {
	for _, pref := range []string{
		"Merge pull request #",
		"Merge branch '",
		`Merge branch "`,
		"Merge remote-tracking branch '",
		"Merge tag '",
		"Auto-merge ",
	} {
		if strings.HasPrefix(subject, pref) {
			return true
		}
	}
	return false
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
