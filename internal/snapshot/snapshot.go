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
	"strings"
	"sync"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
)

// Options controls snapshot generation budgets and timeouts.
type Options struct {
	MaxBytes    int
	GitTimeout  time.Duration
	ScanTimeout time.Duration
}

// DefaultOptions returns fast, cache-friendly defaults for SessionStart hooks.
func DefaultOptions() Options {
	return Options{
		MaxBytes:    budget.DefaultSnapshotMaxBytes,
		GitTimeout:  600 * time.Millisecond,
		ScanTimeout: 250 * time.Millisecond,
	}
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
	"-c", "diff.external=",
	"-c", "gpg.program=false",
	"-c", "gpg.openpgp.program=false",
	"-c", "gpg.ssh.program=false",
	"-c", "gpg.x509.program=false",
	"--no-pager",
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

// Build collects a concise <=1.5 KB workspace snapshot in parallel.
// Returns "" for unreadable or unsafe directories (e.g., $HOME or /).
func Build(ctx context.Context, workspaceDir string, opts Options) string {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = budget.DefaultSnapshotMaxBytes
	}
	if opts.GitTimeout <= 0 {
		opts.GitTimeout = 600 * time.Millisecond
	}
	if opts.ScanTimeout <= 0 {
		opts.ScanTimeout = 250 * time.Millisecond
	}

	if IsUnsafeWorkspaceDir(workspaceDir) {
		return ""
	}
	absDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		return ""
	}
	info, err := os.Stat(absDir)
	if err != nil || !info.IsDir() {
		return ""
	}

	var (
		wg         sync.WaitGroup
		gitSection string
		treeStr    string
		metaLines  []string
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		gitCtx, cancel := context.WithTimeout(ctx, opts.GitTimeout)
		defer cancel()
		gitSection = probeGit(gitCtx, absDir)
	}()

	go func() {
		defer wg.Done()
		scanCtx, cancel := context.WithTimeout(ctx, opts.ScanTimeout)
		defer cancel()
		treeStr = probeTree(scanCtx, absDir)
	}()

	go func() {
		defer wg.Done()
		metaLines = probeProjectMeta(absDir)
	}()

	wg.Wait()

	var b strings.Builder
	fmt.Fprintf(&b, "[Workspace Snapshot] %s\n", filepath.Base(absDir))
	if gitSection != "" {
		b.WriteString(gitSection)
		if !strings.HasSuffix(gitSection, "\n") {
			b.WriteByte('\n')
		}
	}
	for _, line := range metaLines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if treeStr != "" {
		b.WriteString("tree:\n")
		b.WriteString(treeStr)
	}

	out := strings.TrimSpace(b.String())
	if out == "" {
		return ""
	}
	return budget.TruncateUTF8(out, opts.MaxBytes)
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

func probeGit(ctx context.Context, dir string) string {
	gitRoot := findGitRoot(dir)
	if gitRoot == "" {
		return ""
	}

	var (
		wg        sync.WaitGroup
		statusOut string
		statusErr error
		logOut    string
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		statusOut, statusErr = runGit(ctx, dir, "status", "--porcelain=v1", "-b", "--untracked-files=normal", "--", ".")
	}()
	go func() {
		defer wg.Done()
		logOut, _ = runGit(ctx, dir, "log", "-n", "3", "--format=%h %s")
	}()
	wg.Wait()

	var b strings.Builder
	if statusErr == nil && statusOut != "" {
		lines := strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n")
		branch := ""
		var dirty []string
		for _, line := range lines {
			if strings.HasPrefix(line, "## ") {
				branch = parseBranchHeader(line[3:])
				continue
			}
			if strings.TrimSpace(line) != "" {
				dirty = append(dirty, line)
			}
		}
		if branch != "" {
			if len(dirty) == 0 {
				fmt.Fprintf(&b, "git: %s (clean)\n", branch)
			} else {
				fmt.Fprintf(&b, "git: %s (%d changed)\n", branch, len(dirty))
				limit := min(8, len(dirty))
				for i := 0; i < limit; i++ {
					fmt.Fprintf(&b, "  %s\n", dirty[i])
				}
				if len(dirty) > limit {
					fmt.Fprintf(&b, "  ... (+%d more)\n", len(dirty)-limit)
				}
			}
		}
	}

	logTrimmed := strings.TrimSpace(logOut)
	if logTrimmed != "" {
		commits := strings.Split(logTrimmed, "\n")
		b.WriteString("commits:")
		for _, c := range commits {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}
			if len(c) > 76 {
				c = budget.SliceUTF8Bytes(c, 73) + "..."
			}
			fmt.Fprintf(&b, "\n  %s", c)
		}
		b.WriteByte('\n')
	}

	return b.String()
}

func parseBranchHeader(body string) string {
	body = strings.TrimSpace(body)
	for _, prefix := range []string{"No commits yet on ", "Initial commit on "} {
		if strings.HasPrefix(body, prefix) {
			rest := strings.TrimPrefix(body, prefix)
			if i := strings.Index(rest, "..."); i >= 0 {
				rest = rest[:i]
			}
			return strings.TrimSpace(rest) + " (unborn)"
		}
	}
	if strings.HasPrefix(body, "HEAD (no branch)") {
		return "HEAD (detached)"
	}
	return body
}

func probeTree(ctx context.Context, dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	sortDirEntries(entries)

	var b strings.Builder
	const maxTop = 24
	const maxChildren = 8
	shownTop := 0

	for _, e := range entries {
		if ctx.Err() != nil {
			b.WriteString("  ... [scan timeout]\n")
			break
		}
		name := e.Name()
		if e.IsDir() {
			if _, skip := ignoreDirs[name]; skip {
				continue
			}
		} else if name == ".DS_Store" {
			continue
		}

		if shownTop >= maxTop {
			fmt.Fprintf(&b, "  ... (+%d more entries)\n", len(entries)-shownTop)
			break
		}
		shownTop++

		if !e.IsDir() {
			fmt.Fprintf(&b, "  %s\n", name)
			continue
		}

		children, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil || len(children) == 0 {
			fmt.Fprintf(&b, "  %s/\n", name)
			continue
		}
		sortDirEntries(children)
		var childNames []string
		extra := 0
		for _, c := range children {
			cn := c.Name()
			if c.IsDir() {
				if _, skip := ignoreDirs[cn]; skip {
					continue
				}
				cn += "/"
			} else if cn == ".DS_Store" {
				continue
			}
			if len(childNames) < maxChildren {
				childNames = append(childNames, cn)
			} else {
				extra++
			}
		}
		if len(childNames) == 0 {
			fmt.Fprintf(&b, "  %s/\n", name)
		} else if extra > 0 {
			fmt.Fprintf(&b, "  %s/ [%s, +%d]\n", name, strings.Join(childNames, ", "), extra)
		} else {
			fmt.Fprintf(&b, "  %s/ [%s]\n", name, strings.Join(childNames, ", "))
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

var makeTargetRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_.-]*)\s*:(?:[^=]|$)`)

func probeProjectMeta(dir string) []string {
	var lines []string

	// CodeGraph index presence — high-value signal for agent-ready users.
	if st, err := os.Stat(filepath.Join(dir, ".codegraph")); err == nil && st.IsDir() {
		lines = append(lines, "codegraph: indexed (.codegraph/ present — use codegraph_explore first)")
	} else if st, err := os.Stat(filepath.Join(dir, ".codegraph-wsl")); err == nil && st.IsDir() {
		lines = append(lines, "codegraph: indexed (.codegraph-wsl/ present — use codegraph_explore first)")
	}

	// go.mod
	if raw, err := readSmallFile(filepath.Join(dir, "go.mod"), 8192); err == nil {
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
				lines = append(lines, fmt.Sprintf("go: %s (go %s)", mod, goVer))
			} else {
				lines = append(lines, fmt.Sprintf("go: %s", mod))
			}
		}
	}

	// package.json scripts
	if raw, err := readSmallFile(filepath.Join(dir, "package.json"), 32768); err == nil {
		var pkg struct {
			Name    string            `json:"name"`
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(raw, &pkg) == nil && len(pkg.Scripts) > 0 {
			names := make([]string, 0, len(pkg.Scripts))
			for k := range pkg.Scripts {
				names = append(names, k)
			}
			sort.Strings(names)
			extra := ""
			if len(names) > 10 {
				extra = fmt.Sprintf(", +%d", len(names)-10)
				names = names[:10]
			}
			lines = append(lines, fmt.Sprintf("npm scripts: %s%s", strings.Join(names, ", "), extra))
		}
	}

	// Cargo.toml
	if raw, err := readSmallFile(filepath.Join(dir, "Cargo.toml"), 8192); err == nil {
		text := string(raw)
		if strings.Contains(text, "[workspace]") {
			lines = append(lines, "rust: cargo workspace")
		} else {
			lines = append(lines, "rust: cargo crate")
		}
	}

	// pyproject.toml
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		lines = append(lines, "python: pyproject.toml")
	}

	// Makefile targets
	if raw, err := readSmallFile(filepath.Join(dir, "Makefile"), 16384); err == nil {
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
			if len(targets) >= 10 {
				break
			}
		}
		if len(targets) > 0 {
			lines = append(lines, fmt.Sprintf("make targets: %s", strings.Join(targets, ", ")))
		}
	}

	return lines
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
