package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/Dankosik/agent-fast/internal/budget"
)

var (
	rgOnce sync.Once
	rgPath string
)

func findRipgrep() string {
	rgOnce.Do(func() {
		if p, err := budget.LookPathEnriched("rg"); err == nil {
			rgPath = p
		}
	})
	return rgPath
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
	capped := false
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
				if matches >= maxRes {
					capped = true
				} else {
					out = append(out, rel)
					matches++
				}
			case "count":
				if matches >= maxRes {
					capped = true
				} else {
					out = append(out, fmt.Sprintf("%s:%d", rel, len(locs)))
					matches++
				}
			default:
				for _, loc := range locs {
					if matches >= maxRes {
						capped = true
						break
					}
					lineNum := 1 + strings.Count(text[:loc[0]], "\n")
					snippet := strings.ReplaceAll(text[loc[0]:loc[1]], "\n", "\\n")
					out = append(out, fmt.Sprintf("%s:%d:%s", rel, lineNum, snippet))
					matches++
				}
			}
			if capped {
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
				if matches >= maxRes {
					capped = true
					break
				}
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
			}
		}

		if capped {
			break
		}
		if fileMatchCount > 0 {
			if mode == "files_with_matches" {
				if matches >= maxRes {
					capped = true
					break
				}
				out = append(out, rel)
				matches++
			} else if mode == "count" {
				if matches >= maxRes {
					capped = true
					break
				}
				out = append(out, fmt.Sprintf("%s:%d", rel, fileMatchCount))
				matches++
			}
		}
	}

	result := strings.Join(out, "\n")
	if capped {
		if result != "" {
			result += "\n"
		}
		result += fmt.Sprintf("... [capped at maxResults=%d]", maxRes)
	}
	return result, nil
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
