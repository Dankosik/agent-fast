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
	"strings"
	"time"
	"unicode"

	"github.com/Dankosik/agent-fast/internal/budget"
)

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
