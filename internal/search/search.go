package search

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

const (
	MaxQueries      = 20
	MaxResultsLimit = 200
	DefaultMaxRes   = 40
	MaxContextLines = 10
	DefaultTimeout  = 45 * time.Second
	MaxWalkFiles    = 50000
)

// Query describes a single search operation inside a batch_search call.
type Query struct {
	Type          string `json:"type"`
	Pattern       string `json:"pattern"`
	Path          string `json:"path,omitempty"`
	Glob          string `json:"glob,omitempty"`
	FileType      string `json:"fileType,omitempty"`
	Multiline     bool   `json:"multiline,omitempty"`
	OutputMode    string `json:"outputMode,omitempty"` // content | files_with_matches | count
	SortBy        string `json:"sortBy,omitempty"`     // path | mtime
	CaseSensitive *bool  `json:"caseSensitive,omitempty"`
	ContextLines  int    `json:"contextLines,omitempty"`
	MaxResults    int    `json:"maxResults,omitempty"`
}

// Input is the top-level parameter object for batch_search.
type Input struct {
	Cwd      string  `json:"cwd,omitempty"`
	Queries  []Query `json:"queries"`
	MaxChars int     `json:"maxChars,omitempty"`
}

// Result holds the formatted inline-safe output and error flag.
type Result struct {
	Text    string
	IsError bool
}

var (
	rgOnce  sync.Once
	rgPath  string
	gitOnce sync.Once
	gitPath string
)

func findRipgrep() string {
	rgOnce.Do(func() {
		if p, err := budget.LookPathEnriched("rg"); err == nil {
			rgPath = p
		}
	})
	return rgPath
}

func findGit() string {
	gitOnce.Do(func() {
		if p, err := budget.LookPathEnriched("git"); err == nil {
			gitPath = p
		} else {
			gitPath = "git"
		}
	})
	return gitPath
}

var skipWalkDirs = map[string]struct{}{
	".git":         {},
	".hg":          {},
	".svn":         {},
	"node_modules": {},
	"vendor":       {},
	"dist":         {},
	"build":        {},
	"target":       {},
	".next":        {},
	"__pycache__":  {},
	".venv":        {},
	".cache":       {},
}

// Run executes up to 20 search queries concurrently and returns a single
// UTF-8 byte-capped response.
func Run(ctx context.Context, input Input, defaultCwd string) Result {
	if len(input.Queries) == 0 {
		return Result{
			Text:    `Error: 'queries' must be a non-empty array. Example: {"queries":[{"type":"text","pattern":"foo"}]}`,
			IsError: true,
		}
	}
	if len(input.Queries) > MaxQueries {
		return Result{
			Text:    fmt.Sprintf("Error: 'queries' supports at most %d queries per call (got %d).", MaxQueries, len(input.Queries)),
			IsError: true,
		}
	}

	baseCwd, err := resolveBaseCwd(input.Cwd, defaultCwd)
	if err != nil {
		return Result{Text: "Error: " + err.Error(), IsError: true}
	}

	maxBytes := input.MaxChars
	if maxBytes <= 0 {
		maxBytes = budget.DefaultInlineMaxBytes
	}
	if maxBytes < 500 {
		maxBytes = 500
	}
	if maxBytes > budget.DefaultInlineMaxBytes {
		maxBytes = budget.DefaultInlineMaxBytes
	}

	callCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	outputs := make([]queryOutput, len(input.Queries))

	workers := min(8, len(input.Queries))
	jobs := make(chan int, len(input.Queries))
	for i := range input.Queries {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				outputs[idx] = runSingleQuery(callCtx, idx+1, input.Queries[idx], baseCwd)
			}
		}()
	}
	wg.Wait()

	allFailed := true
	for _, out := range outputs {
		if !out.isErr {
			allFailed = false
			break
		}
	}

	return Result{
		Text:    fitQueryOutputs(outputs, maxBytes),
		IsError: allFailed,
	}
}

type queryOutput struct {
	header    string
	body      string
	isErr     bool
	isGitDiff bool
}

func fitQueryOutputs(outputs []queryOutput, maxBytes int) string {
	if len(outputs) == 0 || maxBytes <= 0 {
		return ""
	}
	const sep = "\n\n"
	fullSections := make([]string, len(outputs))
	sizes := make([]int, len(outputs))
	for i, out := range outputs {
		full := out.header + "\n" + out.body
		fullSections[i] = full
		sizes[i] = len(full)
	}

	sepBytes := len(sep) * (len(outputs) - 1)
	avail := maxBytes - sepBytes
	if avail <= 0 {
		return budget.TruncateUTF8(strings.Join(fullSections, sep), maxBytes)
	}

	budgets := budget.WaterFillBudgets(sizes, avail)
	fitted := make([]string, len(outputs))
	for i, out := range outputs {
		secBudget := budgets[i]
		if len(fullSections[i]) <= secBudget {
			fitted[i] = fullSections[i]
			continue
		}
		if out.isGitDiff {
			bodyBudget := secBudget - len(out.header) - 1
			if bodyBudget > 0 {
				fitted[i] = out.header + "\n" + compactGitDiff(out.body, bodyBudget)
				continue
			}
		}
		fitted[i] = budget.TruncateUTF8(fullSections[i], secBudget)
	}

	joined := strings.Join(fitted, sep)
	if len(joined) > maxBytes {
		return budget.TruncateUTF8(joined, maxBytes)
	}
	return joined
}

func resolveBaseCwd(explicitCwd, defaultCwd string) (string, error) {
	raw := strings.TrimSpace(explicitCwd)
	if raw == "" {
		raw = strings.TrimSpace(defaultCwd)
		if raw == "" || snapshot.IsUnsafeWorkspaceDir(raw) {
			return "", errors.New("missing workspace 'cwd' (refusing to scan $HOME or / without explicit cwd)")
		}
	}
	if strings.HasPrefix(raw, "~/") || raw == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			if raw == "~" {
				raw = home
			} else {
				raw = filepath.Join(home, raw[2:])
			}
		}
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("invalid cwd %q: %w", raw, err)
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("cwd does not exist or is not a directory: %s", abs)
	}
	return abs, nil
}

func resolveQueryTarget(baseCwd, relOrAbs string) (string, error) {
	p := strings.TrimSpace(relOrAbs)
	if p == "" {
		return baseCwd, nil
	}
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseCwd, p)
	}
	p = filepath.Clean(p)
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("path not found: %s", p)
	}
	return p, nil
}

func runSingleQuery(ctx context.Context, num int, q Query, baseCwd string) queryOutput {
	qType := strings.ToLower(strings.TrimSpace(q.Type))
	if qType == "" {
		qType = "text"
	}
	if strings.TrimSpace(q.Pattern) == "" {
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s ===", num, qType),
			body:   "Error: 'pattern' is required.",
			isErr:  true,
		}
	}

	target, err := resolveQueryTarget(baseCwd, q.Path)
	if err != nil {
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s: %q ===", num, qType, q.Pattern),
			body:   fmt.Sprintf("Error: %v", err),
			isErr:  true,
		}
	}

	maxRes := q.MaxResults
	if maxRes <= 0 {
		maxRes = DefaultMaxRes
	}
	if maxRes > MaxResultsLimit {
		maxRes = MaxResultsLimit
	}

	ctxLines := q.ContextLines
	if ctxLines < 0 {
		ctxLines = 0
	}
	if ctxLines > MaxContextLines {
		ctxLines = MaxContextLines
	}

	caseSensitive := true
	if q.CaseSensitive != nil {
		caseSensitive = *q.CaseSensitive
	}

	mode := strings.ToLower(strings.TrimSpace(q.OutputMode))
	if mode == "" {
		mode = "content"
	}
	if mode != "content" && mode != "files_with_matches" && mode != "count" {
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s: %q ===", num, qType, q.Pattern),
			body:   fmt.Sprintf("Error: invalid outputMode %q (use content | files_with_matches | count)", q.OutputMode),
			isErr:  true,
		}
	}

	var body string
	switch qType {
	case "text", "regex":
		body, err = runContentSearch(ctx, qType == "text", q, target, baseCwd, mode, caseSensitive, ctxLines, maxRes)
	case "glob":
		body, err = runGlobSearch(ctx, q, target, baseCwd, maxRes)
	case "fuzzy":
		body, err = runFuzzySearch(ctx, q, target, baseCwd, maxRes)
	case "git":
		body, err = runReadOnlyGit(ctx, q.Pattern, target)
	default:
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s ===", num, qType),
			body:   fmt.Sprintf("Error: unsupported query type %q (valid: text, regex, glob, fuzzy, git)", q.Type),
			isErr:  true,
		}
	}

	header := fmt.Sprintf("=== [%d] %s: %s ===", num, qType, q.Pattern)
	if q.Path != "" {
		header = fmt.Sprintf("=== [%d] %s (%s): %s ===", num, qType, q.Path, q.Pattern)
	}
	if err != nil {
		return queryOutput{header: header, body: "Error: " + err.Error(), isErr: true}
	}
	if strings.TrimSpace(body) == "" {
		return queryOutput{header: header, body: "(no matches)"}
	}
	return queryOutput{
		header:    header,
		body:      strings.TrimRight(body, "\n"),
		isGitDiff: qType == "git" && isGitDiffSubcommand(q.Pattern),
	}
}

func runContentSearch(ctx context.Context, fixed bool, q Query, target, baseCwd, mode string, caseSensitive bool, ctxLines, maxRes int) (string, error) {
	if rg := findRipgrep(); rg != "" {
		return runRipgrep(ctx, rg, fixed, q, target, baseCwd, mode, caseSensitive, ctxLines, maxRes)
	}
	return runGoContentFallback(ctx, fixed, q, target, baseCwd, mode, caseSensitive, ctxLines, maxRes)
}

func runRipgrep(ctx context.Context, rg string, fixed bool, q Query, target, baseCwd, mode string, caseSensitive bool, ctxLines, maxRes int) (string, error) {
	args := []string{"--color=never", "--no-heading"}
	if fixed {
		args = append(args, "-F")
	}
	if !caseSensitive {
		args = append(args, "-i")
	}
	if q.Multiline {
		args = append(args, "-U")
	}
	if q.Glob != "" {
		for _, g := range expandGlobPatterns(q.Glob) {
			args = append(args, "-g", g)
		}
	}
	if q.FileType != "" {
		args = append(args, "-t", q.FileType)
	}
	switch mode {
	case "files_with_matches":
		args = append(args, "-l")
	case "count":
		args = append(args, "--count-matches")
	default:
		args = append(args, "-n")
		if ctxLines > 0 {
			args = append(args, "-C", strconv.Itoa(ctxLines))
		}
	}

	// Search root vs single file
	runDir := target
	searchArg := "."
	if st, err := os.Stat(target); err == nil && !st.IsDir() {
		runDir = filepath.Dir(target)
		searchArg = filepath.Base(target)
	}

	args = append(args, "--", q.Pattern, searchArg)
	cmd := exec.CommandContext(ctx, rg, args...)
	cmd.Dir = runDir
	cmd.Env = budget.EnrichedEnviron()

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// Exit code 1 means zero matches in ripgrep.
			return "", nil
		}
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = err.Error()
		}
		return "", errors.New(errText)
	}

	raw := budget.StripANSI(stdout.String())
	lines := strings.Split(strings.TrimRight(raw, "\r\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return "", nil
	}

	prefix := ""
	if rel, err := filepath.Rel(baseCwd, runDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		prefix = filepath.ToSlash(rel) + "/"
	}

	limit := maxRes
	if mode == "content" && ctxLines > 0 {
		limit = maxRes * (2*ctxLines + 2)
	}
	capped := false
	if len(lines) > limit {
		lines = lines[:limit]
		capped = true
	}

	if prefix != "" {
		for i, line := range lines {
			if line == "--" || line == "" {
				continue
			}
			lines[i] = prefix + strings.TrimPrefix(line, "./")
		}
	} else {
		for i, line := range lines {
			lines[i] = strings.TrimPrefix(line, "./")
		}
	}

	out := strings.Join(lines, "\n")
	if capped {
		out += fmt.Sprintf("\n... [capped at maxResults=%d]", maxRes)
	}
	return out, nil
}

func runGoContentFallback(ctx context.Context, fixed bool, q Query, target, baseCwd, mode string, caseSensitive bool, ctxLines, maxRes int) (string, error) {
	var re *regexp.Regexp
	var err error
	if !fixed {
		pat := q.Pattern
		if !caseSensitive {
			pat = "(?i)" + pat
		}
		if q.Multiline {
			pat = "(?s)" + pat
		}
		re, err = regexp.Compile(pat)
		if err != nil {
			return "", fmt.Errorf("invalid regex: %w", err)
		}
	}
	needle := q.Pattern
	if !caseSensitive {
		needle = strings.ToLower(needle)
	}

	var globMatchers []*regexp.Regexp
	if q.Glob != "" {
		for _, g := range expandGlobPatterns(q.Glob) {
			if m, err := globToRegexp(g); err == nil {
				globMatchers = append(globMatchers, m)
			}
		}
	}

	files, err := listFiles(ctx, target, false)
	if err != nil {
		return "", err
	}

	var out []string
	matches := 0
	for _, absPath := range files {
		if ctx.Err() != nil {
			break
		}
		rel, err := filepath.Rel(baseCwd, absPath)
		if err != nil {
			rel = absPath
		}
		rel = filepath.ToSlash(rel)

		if len(globMatchers) > 0 && !matchesAnyGlob(rel, globMatchers) {
			continue
		}

		raw, err := os.ReadFile(absPath)
		if err != nil || len(raw) > 2*1024*1024 || isBinarySample(raw) {
			continue
		}

		text := string(raw)
		if q.Multiline && !fixed {
			locs := re.FindAllStringIndex(text, -1)
			if len(locs) == 0 {
				continue
			}
			switch mode {
			case "files_with_matches":
				out = append(out, rel)
				matches++
			case "count":
				out = append(out, fmt.Sprintf("%s:%d", rel, len(locs)))
				matches++
			default:
				for _, loc := range locs {
					lineNum := 1 + strings.Count(text[:loc[0]], "\n")
					snippet := strings.ReplaceAll(text[loc[0]:loc[1]], "\n", "\\n")
					out = append(out, fmt.Sprintf("%s:%d:%s", rel, lineNum, snippet))
					matches++
					if matches >= maxRes {
						break
					}
				}
			}
			if matches >= maxRes {
				break
			}
			continue
		}

		fileLines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
		fileMatchCount := 0
		for i, line := range fileLines {
			hit := false
			if fixed {
				if caseSensitive {
					hit = strings.Contains(line, needle)
				} else {
					hit = strings.Contains(strings.ToLower(line), needle)
				}
			} else {
				hit = re.MatchString(line)
			}
			if !hit {
				continue
			}
			fileMatchCount++
			if mode == "content" {
				start := max(0, i-ctxLines)
				end := min(len(fileLines)-1, i+ctxLines)
				for k := start; k <= end; k++ {
					sep := ":"
					if k != i {
						sep = "-"
					}
					out = append(out, fmt.Sprintf("%s:%d%s%s", rel, k+1, sep, fileLines[k]))
				}
				matches++
				if matches >= maxRes {
					break
				}
			}
		}

		if fileMatchCount > 0 {
			if mode == "files_with_matches" {
				out = append(out, rel)
				matches++
			} else if mode == "count" {
				out = append(out, fmt.Sprintf("%s:%d", rel, fileMatchCount))
				matches++
			}
		}
		if matches >= maxRes {
			break
		}
	}

	return strings.Join(out, "\n"), nil
}

func runGlobSearch(ctx context.Context, q Query, target, baseCwd string, maxRes int) (string, error) {
	files, err := listFiles(ctx, target, true)
	if err != nil {
		return "", err
	}

	patterns := expandGlobPatterns(q.Pattern)
	matchers := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		// Recover bare keywords (no glob meta) into substring glob
		if !strings.ContainsAny(p, "*?[") {
			p = "*" + p + "*"
		}
		re, err := globToRegexp(p)
		if err != nil {
			return "", fmt.Errorf("invalid glob %q: %w", q.Pattern, err)
		}
		matchers = append(matchers, re)
	}

	type hit struct {
		rel   string
		mtime time.Time
	}
	var hits []hit
	sortMtime := strings.EqualFold(strings.TrimSpace(q.SortBy), "mtime")

	for _, absPath := range files {
		if ctx.Err() != nil {
			break
		}
		rel, err := filepath.Rel(baseCwd, absPath)
		if err != nil {
			rel = absPath
		}
		rel = filepath.ToSlash(rel)
		if !matchesAnyGlob(rel, matchers) {
			continue
		}
		var mt time.Time
		if sortMtime {
			if st, err := os.Stat(absPath); err == nil {
				mt = st.ModTime()
			}
		}
		hits = append(hits, hit{rel: rel, mtime: mt})
	}

	if sortMtime {
		sort.Slice(hits, func(i, j int) bool {
			if !hits[i].mtime.Equal(hits[j].mtime) {
				return hits[i].mtime.After(hits[j].mtime)
			}
			return hits[i].rel < hits[j].rel
		})
	} else {
		sort.Slice(hits, func(i, j int) bool {
			return hits[i].rel < hits[j].rel
		})
	}

	capped := false
	if len(hits) > maxRes {
		hits = hits[:maxRes]
		capped = true
	}

	lines := make([]string, 0, len(hits)+1)
	for _, h := range hits {
		lines = append(lines, h.rel)
	}
	if capped {
		lines = append(lines, fmt.Sprintf("... [capped at maxResults=%d]", maxRes))
	}
	return strings.Join(lines, "\n"), nil
}

func runFuzzySearch(ctx context.Context, q Query, target, baseCwd string, maxRes int) (string, error) {
	files, err := listFiles(ctx, target, true)
	if err != nil {
		return "", err
	}

	tokens := strings.Fields(strings.ToLower(q.Pattern))
	if len(tokens) == 0 {
		return "", nil
	}

	type scored struct {
		rel   string
		score int
	}
	var hits []scored
	for _, absPath := range files {
		if ctx.Err() != nil {
			break
		}
		rel, err := filepath.Rel(baseCwd, absPath)
		if err != nil {
			rel = absPath
		}
		rel = filepath.ToSlash(rel)
		if s, ok := fuzzyScore(rel, tokens); ok {
			hits = append(hits, scored{rel: rel, score: s})
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if len(hits[i].rel) != len(hits[j].rel) {
			return len(hits[i].rel) < len(hits[j].rel)
		}
		return hits[i].rel < hits[j].rel
	})

	if len(hits) > maxRes {
		hits = hits[:maxRes]
	}
	lines := make([]string, len(hits))
	for i, h := range hits {
		lines[i] = h.rel
	}
	return strings.Join(lines, "\n"), nil
}

func fuzzyScore(path string, tokens []string) (int, bool) {
	lower := strings.ToLower(path)
	base := strings.ToLower(filepath.Base(path))
	total := 0

	for _, tok := range tokens {
		if idx := strings.Index(base, tok); idx >= 0 {
			total += 120 - idx
			if idx == 0 {
				total += 40
			}
			continue
		}
		if idx := strings.Index(lower, tok); idx >= 0 {
			total += 70
			continue
		}
		// Subsequence match
		s, ok := subseqScore(lower, tok)
		if !ok {
			return 0, false
		}
		total += s
	}
	return total, true
}

func subseqScore(haystack, needle string) (int, bool) {
	hi := 0
	score := 0
	prevHit := -2
	for _, nr := range needle {
		found := false
		for hi < len(haystack) {
			ch := rune(haystack[hi])
			if ch == nr {
				score += 5
				if hi == prevHit+1 {
					score += 6
				}
				if hi == 0 || !unicode.IsLetter(rune(haystack[hi-1])) && !unicode.IsDigit(rune(haystack[hi-1])) {
					score += 8
				}
				prevHit = hi
				hi++
				found = true
				break
			}
			hi++
		}
		if !found {
			return 0, false
		}
	}
	return score, true
}

func listFiles(ctx context.Context, target string, preferRg bool) ([]string, error) {
	st, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return []string{target}, nil
	}

	if preferRg {
		if rg := findRipgrep(); rg != "" {
			cmd := exec.CommandContext(ctx, rg, "--files", "--color=never")
			cmd.Dir = target
			cmd.Env = budget.EnrichedEnviron()
			var stdout bytes.Buffer
			cmd.Stdout = &stdout
			if err := cmd.Run(); err == nil {
				var out []string
				sc := bufio.NewScanner(&stdout)
				for sc.Scan() {
					line := strings.TrimSpace(sc.Text())
					if line == "" {
						continue
					}
					out = append(out, filepath.Join(target, filepath.FromSlash(line)))
					if len(out) >= MaxWalkFiles {
						break
					}
				}
				return out, nil
			}
		}
	}

	var files []string
	err = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != target {
				if _, skip := skipWalkDirs[d.Name()]; skip {
					return filepath.SkipDir
				}
			}
			return nil
		}
		files = append(files, p)
		if len(files) >= MaxWalkFiles {
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return nil, err
	}
	return files, nil
}

// --- Read-only git execution ---

var readOnlyGitSubcommands = map[string]struct{}{
	"status":     {},
	"diff":       {},
	"log":        {},
	"show":       {},
	"branch":     {},
	"rev-parse":  {},
	"ls-files":   {},
	"ls-tree":    {},
	"merge-base": {},
	"blame":      {},
	"shortlog":   {},
	"describe":   {},
	"tag":        {},
	"remote":     {},
	"worktree":   {},
	"stash":      {},
}

var forbiddenGitFlags = map[string]struct{}{
	"-c":            {},
	"--config":      {},
	"--config-env":  {},
	"--exec-path":   {},
	"--ext-diff":    {},
	"--textconv":    {},
	"--output":      {},
	"--exec":        {},
	"--upload-pack": {},
	"--git-dir":     {},
	"--work-tree":   {},
}

func runReadOnlyGit(ctx context.Context, pattern, dir string) (string, error) {
	tokens, err := splitShellTokens(pattern)
	if err != nil {
		return "", err
	}
	if len(tokens) == 0 {
		return "", errors.New("empty git query")
	}
	if tokens[0] == "git" {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return "", errors.New("missing git subcommand")
	}

	sub := tokens[0]
	if _, ok := readOnlyGitSubcommands[sub]; !ok {
		return "", fmt.Errorf("git subcommand %q is not allowed (read-only allowlist only)", sub)
	}
	subArgs := tokens[1:]
	if err := validateReadOnlyGitArgs(sub, subArgs); err != nil {
		return "", err
	}

	fullArgs := []string{
		"--no-optional-locks",
		"-c", "core.quotePath=false",
		"--no-pager",
		sub,
	}
	switch sub {
	case "diff", "show", "log":
		fullArgs = append(fullArgs, "--no-ext-diff")
		fullArgs = append(fullArgs, subArgs...)
	case "stash":
		if len(subArgs) > 0 {
			fullArgs = append(fullArgs, subArgs[0], "--no-ext-diff")
			fullArgs = append(fullArgs, subArgs[1:]...)
		}
	default:
		fullArgs = append(fullArgs, subArgs...)
	}

	cmd := exec.CommandContext(ctx, findGit(), fullArgs...)
	cmd.Dir = dir
	cmd.Env = append(budget.EnrichedEnviron(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return budget.StripANSI(stdout.String()), nil
}

func validateReadOnlyGitArgs(sub string, args []string) error {
	for _, a := range args {
		flagName := a
		if eq := strings.IndexByte(a, '='); eq > 0 {
			flagName = a[:eq]
		}
		if _, bad := forbiddenGitFlags[flagName]; bad {
			return fmt.Errorf("git flag %q is forbidden in read-only mode", flagName)
		}
	}

	switch sub {
	case "branch":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				return errors.New("git branch with positional arguments is disallowed (use --list / -a / --show-current)")
			}
			flag := a
			if eq := strings.IndexByte(a, '='); eq > 0 {
				flag = a[:eq]
			}
			switch flag {
			case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose", "--list", "-l",
				"--show-current", "--no-abbrev", "--abbrev", "--no-color", "--color",
				"--ignore-case", "-i", "--merged", "--no-merged", "--contains", "--no-contains",
				"--points-at", "--sort", "--format", "--column", "--no-column", "-q", "--quiet":
			default:
				return fmt.Errorf("git branch flag %q is not allowed in read-only mode", a)
			}
		}
	case "tag":
		hasList := len(args) == 0
		for _, a := range args {
			if a == "-l" || a == "--list" {
				hasList = true
				continue
			}
			if strings.HasPrefix(a, "-") {
				flag := a
				if eq := strings.IndexByte(a, '='); eq > 0 {
					flag = a[:eq]
				}
				switch flag {
				case "-n", "--sort", "--contains", "--no-contains", "--points-at", "--merged", "--no-merged", "--format", "-i", "--ignore-case":
				default:
					return fmt.Errorf("git tag flag %q is not allowed in read-only mode", a)
				}
			} else if !hasList {
				return errors.New("git tag creation is disallowed (use 'tag --list [pattern]')")
			}
		}
	case "remote":
		if len(args) > 0 {
			switch args[0] {
			case "-v", "--verbose", "show", "get-url":
			default:
				return fmt.Errorf("git remote action %q is not allowed in read-only mode", args[0])
			}
		}
	case "worktree":
		if len(args) == 0 {
			return errors.New("git worktree requires explicit 'list' action in read-only mode")
		}
		if args[0] != "list" {
			return fmt.Errorf("git worktree action %q is not allowed in read-only mode (only 'list' is allowed)", args[0])
		}
		for _, a := range args[1:] {
			switch a {
			case "--porcelain", "-v", "--verbose", "-z":
			default:
				return fmt.Errorf("git worktree list argument %q is not allowed in read-only mode", a)
			}
		}
	case "stash":
		if len(args) == 0 {
			return errors.New("git stash requires explicit 'list' or 'show' action in read-only mode")
		}
		switch args[0] {
		case "list":
			if err := validateStashListArgs(args[1:]); err != nil {
				return err
			}
		case "show":
			if err := validateStashShowArgs(args[1:]); err != nil {
				return err
			}
		default:
			return fmt.Errorf("git stash action %q is not allowed in read-only mode (only 'list' and 'show' are allowed)", args[0])
		}
	}
	return nil
}

func validateStashListArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return fmt.Errorf("git stash list positional argument %q is not allowed in read-only mode", a)
		}
		// Allow numeric shorthands like -5, -n5, -U3.
		if len(a) > 1 && isAllASCIIDigits(a[1:]) {
			continue
		}
		if (strings.HasPrefix(a, "-n") || strings.HasPrefix(a, "-U")) && len(a) > 2 && isAllASCIIDigits(a[2:]) {
			continue
		}
		flag, hasEq := a, false
		if eq := strings.IndexByte(a, '='); eq > 0 {
			flag = a[:eq]
			hasEq = true
		}
		switch flag {
		case "-n", "--max-count", "--format", "--date", "--skip", "-U", "--unified":
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Errorf("git stash list flag %q requires a value", a)
				}
				i++
			}
		case "--oneline", "--stat", "--numstat", "--shortstat", "--name-only", "--name-status",
			"--summary", "--raw", "--pretty", "--color", "--no-color", "--abbrev",
			"--abbrev-commit", "--no-abbrev-commit", "--relative-date",
			"-p", "--patch", "-s", "--no-patch", "-w", "--ignore-all-space",
			"-b", "--ignore-space-change", "-q", "--quiet":
		default:
			return fmt.Errorf("git stash list flag %q is not allowed in read-only mode", a)
		}
	}
	return nil
}

func validateStashShowArgs(args []string) error {
	posCount := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			posCount++
			if posCount > 1 {
				return fmt.Errorf("git stash show accepts at most one stash reference (unexpected %q)", a)
			}
			switch a {
			case "push", "pop", "apply", "drop", "clear", "save", "branch", "create", "store":
				return fmt.Errorf("git stash show argument %q is not allowed in read-only mode", a)
			}
			continue
		}
		if strings.HasPrefix(a, "-U") && len(a) > 2 && isAllASCIIDigits(a[2:]) {
			continue
		}
		flag, hasEq := a, false
		if eq := strings.IndexByte(a, '='); eq > 0 {
			flag = a[:eq]
			hasEq = true
		}
		switch flag {
		case "-U", "--unified":
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Errorf("git stash show flag %q requires a value", a)
				}
				i++
			}
		case "-p", "--patch", "-u", "--include-untracked", "--only-untracked", "--no-include-untracked",
			"--stat", "--numstat", "--shortstat", "--name-only", "--name-status",
			"--summary", "--raw", "-s", "--no-patch", "--color", "--no-color", "--abbrev",
			"-w", "--ignore-all-space", "-b", "--ignore-space-change",
			"-M", "--find-renames", "-C", "--find-copies", "-q", "--quiet":
		default:
			return fmt.Errorf("git stash show flag %q is not allowed in read-only mode", a)
		}
	}
	return nil
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// --- Stat-first git diff / show compaction ---

type diffFileStat struct {
	path   string
	adds   int
	dels   int
	binary bool
}

func isGitDiffSubcommand(pattern string) bool {
	tokens, err := splitShellTokens(pattern)
	if err != nil || len(tokens) == 0 {
		return false
	}
	if tokens[0] == "git" {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return false
	}
	switch tokens[0] {
	case "diff", "show":
		return true
	case "stash":
		return len(tokens) > 1 && tokens[1] == "show"
	default:
		return false
	}
}

// compactGitDiff scans an already-captured git diff/show payload in Go and,
// when it exceeds maxBytes, prepends a compact per-file (+A/-D) summary
// (capped to ~35% of maxBytes) before truncating the diff body in the
// remaining budget. Guarantees len(out) <= maxBytes and valid UTF-8.
func compactGitDiff(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(raw) <= maxBytes {
		return raw
	}
	if maxBytes < 120 {
		return budget.TruncateUTF8(raw, maxBytes)
	}

	files := parseDiffGitStats(raw)
	if len(files) == 0 {
		return budget.TruncateUTF8(raw, maxBytes)
	}

	summaryBudget := (maxBytes * 35) / 100
	var sb strings.Builder
	if len(files) == 1 {
		sb.WriteString("[diff summary: 1 file]")
	} else {
		fmt.Fprintf(&sb, "[diff summary: %d files]", len(files))
	}

	included := 0
	for i, f := range files {
		var entry string
		if f.binary && f.adds == 0 && f.dels == 0 {
			entry = fmt.Sprintf("\n  %s (binary)", f.path)
		} else {
			entry = fmt.Sprintf("\n  %s (+%d/-%d)", f.path, f.adds, f.dels)
		}
		remainingAfter := len(files) - (i + 1)
		needed := len(entry)
		if remainingAfter > 0 {
			needed += len(fmt.Sprintf("\n  ... (+%d more files)", remainingAfter))
		}
		if sb.Len()+needed > summaryBudget {
			if included == 0 {
				return budget.TruncateUTF8(raw, maxBytes)
			}
			fmt.Fprintf(&sb, "\n  ... (+%d more files)", len(files)-included)
			break
		}
		sb.WriteString(entry)
		included++
	}

	summary := sb.String()
	bodyBudget := maxBytes - len(summary) - 2
	if bodyBudget < 64 {
		return budget.TruncateUTF8(raw, maxBytes)
	}

	body := budget.TruncateUTF8(raw, bodyBudget)
	out := summary + "\n\n" + body
	if len(out) > maxBytes {
		return budget.TruncateUTF8(out, maxBytes)
	}
	return out
}

func parseDiffGitStats(raw string) []diffFileStat {
	var files []diffFileStat
	var cur *diffFileStat
	inHunk := false

	rem := raw
	for len(rem) > 0 {
		var line string
		if nl := strings.IndexByte(rem, '\n'); nl >= 0 {
			line = rem[:nl]
			rem = rem[nl+1:]
		} else {
			line = rem
			rem = ""
		}
		line = strings.TrimSuffix(line, "\r")

		if strings.HasPrefix(line, "diff --git ") {
			files = append(files, diffFileStat{path: parseDiffGitPath(line)})
			cur = &files[len(files)-1]
			inHunk = false
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			continue
		}
		if !inHunk {
			if strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch" {
				cur.binary = true
				continue
			}
			if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
				continue
			}
		}
		if strings.HasPrefix(line, "+") {
			cur.adds++
		} else if strings.HasPrefix(line, "-") {
			cur.dels++
		}
	}
	return files
}

func parseDiffGitPath(line string) string {
	rest := strings.TrimSpace(strings.TrimPrefix(line, "diff --git "))
	if rest == "" {
		return ""
	}
	// Exact fast path for unquoted "a/<p> b/<p>" (handles spaces and "/b/" in <p>).
	if strings.HasPrefix(rest, "a/") && len(rest) >= 5 && (len(rest)-5)%2 == 0 {
		half := (len(rest) - 5) / 2
		if rest[2+half:2+half+3] == " b/" && rest[2:2+half] == rest[2+half+3:] {
			return rest[2 : 2+half]
		}
	}
	// Quoted paths (embedded quotes/tabs or core.quotePath=true).
	if strings.HasPrefix(rest, `"`) {
		if toks, err := splitShellTokens(rest); err == nil && len(toks) >= 2 {
			a := strings.TrimPrefix(toks[0], "a/")
			b := strings.TrimPrefix(toks[1], "b/")
			if a == b {
				return b
			}
			return a + " -> " + b
		}
	}
	// Renamed or copied paths: "a/<old> b/<new>".
	if strings.HasPrefix(rest, "a/") {
		if idx := strings.LastIndex(rest, " b/"); idx >= 2 {
			a := rest[2:idx]
			b := rest[idx+3:]
			if a == b {
				return b
			}
			return a + " -> " + b
		}
	}
	// Fallback for --no-prefix ("<p> <p>" or "<old> <new>").
	if len(rest) >= 3 && (len(rest)-1)%2 == 0 {
		half := (len(rest) - 1) / 2
		if rest[half] == ' ' && rest[:half] == rest[half+1:] {
			return rest[:half]
		}
	}
	fields := strings.Fields(rest)
	if len(fields) > 0 {
		return strings.TrimPrefix(fields[len(fields)-1], "b/")
	}
	return rest
}

func splitShellTokens(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
		case inDouble:
			if ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else if ch == '"' {
				inDouble = false
			} else {
				cur.WriteByte(ch)
			}
		default:
			switch ch {
			case '\'':
				inSingle = true
				hasToken = true
			case '"':
				inDouble = true
				hasToken = true
			case '\\':
				if i+1 < len(s) {
					i++
					cur.WriteByte(s[i])
					hasToken = true
				}
			case ' ', '\t', '\n', '\r':
				if hasToken {
					tokens = append(tokens, cur.String())
					cur.Reset()
					hasToken = false
				}
			default:
				cur.WriteByte(ch)
				hasToken = true
			}
		}
	}
	if inSingle || inDouble {
		return nil, errors.New("unclosed quote in git query")
	}
	if hasToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

// --- Glob helpers ---

func expandGlobPatterns(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// Recover common LLM mistake: regex '|' alternation outside braces.
	if strings.Contains(raw, "|") && !strings.Contains(raw, "{") {
		parts := strings.Split(raw, "|")
		var out []string
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	// Expand single-level {a,b,c} brace group.
	open := strings.IndexByte(raw, '{')
	closeIdx := strings.IndexByte(raw, '}')
	if open >= 0 && closeIdx > open {
		prefix := raw[:open]
		suffix := raw[closeIdx+1:]
		alts := strings.Split(raw[open+1:closeIdx], ",")
		var out []string
		for _, a := range alts {
			out = append(out, prefix+strings.TrimSpace(a)+suffix)
		}
		return out
	}
	return []string{raw}
}

func globToRegexp(pattern string) (*regexp.Regexp, error) {
	p := filepath.ToSlash(strings.TrimSpace(pattern))
	hasSlash := strings.Contains(p, "/")

	var b strings.Builder
	if hasSlash {
		b.WriteString("^")
		p = strings.TrimPrefix(p, "./")
	} else {
		// Match anywhere in path or basename
		b.WriteString("(^|/)")
	}

	for i := 0; i < len(p); i++ {
		ch := p[i]
		switch ch {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					b.WriteString("(.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[', ']':
			b.WriteByte(ch)
		default:
			if strings.ContainsRune(`.+()|\^$`, rune(ch)) {
				b.WriteByte('\\')
			}
			b.WriteByte(ch)
		}
	}
	b.WriteByte('$')
	return regexp.Compile(b.String())
}

func matchesAnyGlob(rel string, matchers []*regexp.Regexp) bool {
	base := filepath.Base(rel)
	for _, m := range matchers {
		if m.MatchString(rel) || m.MatchString(base) {
			return true
		}
	}
	return false
}

func isBinarySample(data []byte) bool {
	n := min(8192, len(data))
	for i := 0; i < n; i++ {
		if data[i] == 0 {
			return true
		}
	}
	return false
}
