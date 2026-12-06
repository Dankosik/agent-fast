package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Dankosik/agent-fast/internal/budget"
)

var (
	gitOnce sync.Once
	gitPath string
)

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

// --- Read-only git execution ---

var readOnlyGitSubcommands = map[string]struct{}{
	"status":     {},
	"diff":       {},
	"log":        {},
	"show":       {},
	"branch":     {},
	"rev-parse":  {},
	"rev-list":   {},
	"grep":       {},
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
	}
	if sub == "grep" {
		fullArgs = append(fullArgs, "-c", "grep.fallbackToNoIndex=false")
	}
	fullArgs = append(fullArgs, sub)
	switch sub {
	case "diff", "show", "log":
		fullArgs = append(fullArgs, "--no-ext-diff")
		fullArgs = append(fullArgs, subArgs...)
	case "rev-list":
		fullArgs = append(fullArgs, "--no-ext-diff", "--no-textconv")
		fullArgs = append(fullArgs, subArgs...)
	case "grep":
		fullArgs = append(fullArgs, "--no-textconv")
		fullArgs = append(fullArgs, subArgs...)
	case "stash":
		if len(subArgs) > 0 {
			fullArgs = append(fullArgs, subArgs[0], "--no-ext-diff")
			fullArgs = append(fullArgs, subArgs[1:]...)
		}
	default:
		fullArgs = append(fullArgs, subArgs...)
	}

	runDir := dir
	if st, err := os.Stat(dir); err == nil && !st.IsDir() {
		runDir = filepath.Dir(dir)
	}

	cmd := exec.CommandContext(ctx, findGit(), fullArgs...)
	cmd.Dir = runDir
	cmd.Env = append(budget.EnrichedEnviron(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if sub == "grep" && errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			// Exit code 1 with empty stderr means zero matches in git grep.
			return "", nil
		}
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
		if err := validateBranchArgs(args); err != nil {
			return err
		}
	case "grep":
		if err := validateGrepArgs(args); err != nil {
			return err
		}
	case "rev-list":
		if err := validateRevListArgs(args); err != nil {
			return err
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

func validateBranchArgs(args []string) error {
	hasList := false
	hasPositional := false
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDoubleDash {
			hasPositional = true
			continue
		}
		if a == "--" {
			afterDoubleDash = true
			continue
		}
		if a == "-l" || a == "--list" {
			hasList = true
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			hasPositional = true
			continue
		}
		// Allow bundled short read-only list flags such as -al, -av, -vv.
		if !strings.HasPrefix(a, "--") && len(a) > 2 {
			validBundle := true
			bundleHasList := false
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'a', 'r', 'v', 'i', 'q':
				case 'l':
					bundleHasList = true
				default:
					validBundle = false
				}
			}
			if validBundle {
				if bundleHasList {
					hasList = true
				}
				continue
			}
			return fmt.Errorf("git branch flag %q is not allowed in read-only mode", a)
		}
		flag, hasEq := a, false
		if eq := strings.IndexByte(a, '='); eq > 0 {
			flag = a[:eq]
			hasEq = true
		}
		switch flag {
		case "--sort", "--format", "--points-at":
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Errorf("git branch flag %q requires a value", a)
				}
				i++
			}
		case "-a", "--all", "-r", "--remotes", "-v", "--verbose",
			"--show-current", "--no-abbrev", "--abbrev", "--no-color", "--color",
			"--ignore-case", "-i", "--merged", "--no-merged", "--contains", "--no-contains",
			"--column", "--no-column", "-q", "--quiet":
		default:
			return fmt.Errorf("git branch flag %q is not allowed in read-only mode", a)
		}
	}
	if hasPositional && !hasList {
		return errors.New("git branch with positional arguments is disallowed (use --list / -l with patterns, or -a / --show-current)")
	}
	return nil
}

func validateGrepArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			// Remaining tokens are pattern/pathspecs, not git grep flags.
			return nil
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			flag := a
			if eq := strings.IndexByte(a, '='); eq > 0 {
				flag = a[:eq]
			}
			switch flag {
			case "--cached", "--no-cached", "--index",
				"--untracked", "--no-untracked",
				"--exclude-standard", "--no-exclude-standard",
				"--recurse-submodules", "--no-recurse-submodules",
				"--invert-match", "--no-invert-match",
				"--ignore-case", "--no-ignore-case",
				"--word-regexp", "--no-word-regexp",
				"--text", "--no-text", "--no-textconv",
				"--recursive", "--no-recursive", "--max-depth",
				"--extended-regexp", "--no-extended-regexp",
				"--basic-regexp", "--no-basic-regexp",
				"--fixed-strings", "--no-fixed-strings",
				"--perl-regexp", "--no-perl-regexp",
				"--line-number", "--no-line-number",
				"--column", "--no-column",
				"--full-name", "--no-full-name",
				"--files-with-matches", "--no-files-with-matches",
				"--name-only", "--no-name-only",
				"--files-without-match", "--no-files-without-match",
				"--null", "--no-null",
				"--only-matching", "--no-only-matching",
				"--count", "--no-count",
				"--color", "--no-color",
				"--break", "--no-break",
				"--heading", "--no-heading",
				"--context", "--no-context",
				"--before-context", "--after-context",
				"--threads", "--no-threads",
				"--show-function", "--no-show-function",
				"--function-context", "--no-function-context",
				"--and", "--or", "--not",
				"--quiet", "--no-quiet",
				"--all-match", "--no-all-match",
				"--max-count", "--no-max-count",
				"--no-open-files-in-pager", "--no-ext-grep":
			default:
				return fmt.Errorf("git grep flag %q is not allowed in read-only mode", flag)
			}
			continue
		}
		// Allow -NUM context shorthand (e.g. -3).
		if isAllASCIIDigits(a[1:]) {
			continue
		}
		// Inspect short flags and bundled short flags (blocks -f, -O, -c, -f/etc/passwd, -iO/bin/sh, etc.).
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'v', 'i', 'w', 'a', 'I', 'r', 'E', 'G', 'F', 'P',
				'n', 'h', 'H', 'l', 'L', 'z', 'o', 'p', 'W', 'q':
			case 'e':
				// -e consumes the remainder of this token as pattern, or the next token if at end.
				if j+1 == len(a) && i+1 < len(args) {
					i++
				}
				j = len(a)
			case 'A', 'B', 'C', 'm':
				// Numeric-value flags: allow separate arg or attached ASCII digits (e.g. -C3, -m5).
				if j+1 < len(a) {
					if !isAllASCIIDigits(a[j+1:]) {
						return fmt.Errorf("git grep flag %q is not allowed in read-only mode", a)
					}
					j = len(a)
				}
			default:
				return fmt.Errorf("git grep flag %q is not allowed in read-only mode", a)
			}
		}
	}
	return nil
}

func validateRevListArgs(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return nil
		}
		if strings.HasPrefix(a, "--filter=") {
			val := strings.TrimPrefix(a, "--filter=")
			if strings.Contains(val, "sparse:path=") || val == "sparse:path" {
				return fmt.Errorf("git rev-list filter %q is forbidden in read-only mode", a)
			}
		} else if a == "--filter" && i+1 < len(args) {
			val := args[i+1]
			if strings.Contains(val, "sparse:path=") || val == "sparse:path" {
				return fmt.Errorf("git rev-list filter %q is forbidden in read-only mode", val)
			}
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
