package budget

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

var (
	enrichedPathOnce sync.Once
	enrichedPathVal  string
)

// EnrichedPATH returns the current PATH with any missing, existing standard
// user/system tool directories appended at the end (preserving current PATH
// precedence). The directory probes are cached once per process via sync.Once.
func EnrichedPATH() string {
	enrichedPathOnce.Do(func() {
		home, _ := os.UserHomeDir()
		enrichedPathVal = buildEnrichedPATH(os.Getenv("PATH"), standardToolDirs(home))
	})
	return enrichedPathVal
}

// EnrichedEnviron returns a fresh copy of os.Environ() with PATH replaced by
// EnrichedPATH(). Returning a fresh slice makes it safe for concurrent callers
// to append extra variables (e.g. GIT_TERMINAL_PROMPT=0) without data races.
func EnrichedEnviron() []string {
	return mergePathIntoEnviron(os.Environ(), EnrichedPATH())
}

// LookPathEnriched resolves an executable name against EnrichedPATH() without
// mutating the process environment.
func LookPathEnriched(bin string) (string, error) {
	return lookPathInPATH(bin, EnrichedPATH())
}

func standardToolDirs(home string) []string {
	dirs := make([]string, 0, 5)
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
		)
	}
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/usr/local/bin",
	)
	return dirs
}

func buildEnrichedPATH(currentPATH string, candidates []string) string {
	existing := filepath.SplitList(currentPATH)
	parts := make([]string, 0, len(existing)+len(candidates))
	seen := make(map[string]struct{}, len(existing)+len(candidates))

	for _, dir := range existing {
		if dir == "" {
			continue
		}
		parts = append(parts, dir)
		seen[filepath.Clean(dir)] = struct{}{}
	}

	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		clean := filepath.Clean(dir)
		if _, dup := seen[clean]; dup {
			continue
		}
		st, err := os.Stat(clean)
		if err != nil || !st.IsDir() {
			continue
		}
		seen[clean] = struct{}{}
		parts = append(parts, clean)
	}

	return strings.Join(parts, string(os.PathListSeparator))
}

func mergePathIntoEnviron(base []string, enrichedPath string) []string {
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "PATH=") {
			if !replaced {
				out = append(out, "PATH="+enrichedPath)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "PATH="+enrichedPath)
	}
	return out
}

func lookPathInPATH(bin, pathEnv string) (string, error) {
	if bin == "" {
		return "", &exec.Error{Name: bin, Err: exec.ErrNotFound}
	}
	if strings.ContainsRune(bin, filepath.Separator) {
		return exec.LookPath(bin)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, bin)
		if isExecutableFile(candidate) {
			if !filepath.IsAbs(candidate) {
				if abs, err := filepath.Abs(candidate); err == nil {
					return abs, nil
				}
			}
			return candidate, nil
		}
	}
	return "", &exec.Error{Name: bin, Err: exec.ErrNotFound}
}

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}
