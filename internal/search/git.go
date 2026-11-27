package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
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
