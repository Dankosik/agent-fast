package budget

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
)

var (
	enrichedEnvOnce     sync.Once
	enrichedPathVal     string
	enrichedEnvDefaults [][2]string
)

func initEnrichedEnv() {
	enrichedEnvOnce.Do(func() {
		envHome, _ := os.UserHomeDir()
		osHome := osAccountHomeDir()
		homes := uniqueHomeDirs(envHome, osHome)
		extra := envToolDirs(os.Getenv("CARGO_HOME"), os.Getenv("GOPATH"))
		enrichedPathVal = enrichedPATH(os.Getenv("PATH"), homes, extra)
		enrichedEnvDefaults = fallbackToolEnv(envHome, osHome)
	})
}

// EnrichedPATH returns the current PATH with any missing, existing standard
// user/system tool directories appended at the end (preserving current PATH
// precedence). It probes both $HOME and the OS account's real home directory
// (for isolated-$HOME profiles), plus $CARGO_HOME/bin and $GOPATH/bin.
// The directory probes are cached once per process via sync.Once.
func EnrichedPATH() string {
	initEnrichedEnv()
	return enrichedPathVal
}

// EnrichedEnviron returns a fresh copy of os.Environ() with PATH replaced by
// EnrichedPATH() and, under isolated-$HOME profiles where the profile lacks
// Cargo/Rustup state, fallback CARGO_HOME/RUSTUP_HOME pointing to the OS
// account's existing directories (never overriding existing non-empty vars).
// Returning a fresh slice makes it safe for concurrent callers to append extra
// variables (e.g. GIT_TERMINAL_PROMPT=0) without data races.
func EnrichedEnviron() []string {
	initEnrichedEnv()
	return mergeEnrichedEnviron(os.Environ(), enrichedPathVal, enrichedEnvDefaults)
}

// FallbackToolEnv returns a fresh copy of any isolated-$HOME fallback env
// defaults (such as CARGO_HOME / RUSTUP_HOME pointing to the OS account's
// existing directories when $HOME differs and lacks them).
func FallbackToolEnv() [][2]string {
	initEnrichedEnv()
	if len(enrichedEnvDefaults) == 0 {
		return nil
	}
	out := make([][2]string, len(enrichedEnvDefaults))
	copy(out, enrichedEnvDefaults)
	return out
}

// LookPathEnriched resolves an executable name against EnrichedPATH() without
// mutating the process environment.
func LookPathEnriched(bin string) (string, error) {
	return lookPathInPATH(bin, EnrichedPATH())
}

func osAccountHomeDir() string {
	u, err := user.Current()
	if err != nil || u == nil {
		return ""
	}
	return u.HomeDir
}

func uniqueHomeDirs(envHome, osHome string) []string {
	homes := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, raw := range []string{envHome, osHome} {
		if raw == "" {
			continue
		}
		clean := filepath.Clean(raw)
		key := canonicalDirKey(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		homes = append(homes, clean)
	}
	return homes
}

func canonicalDirKey(clean string) string {
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func envToolDirs(cargoHome, goPath string) []string {
	var dirs []string
	if c := strings.TrimSpace(cargoHome); c != "" {
		dirs = append(dirs, filepath.Join(c, "bin"))
	}
	for _, entry := range filepath.SplitList(goPath) {
		if g := strings.TrimSpace(entry); g != "" {
			dirs = append(dirs, filepath.Join(g, "bin"))
		}
	}
	return dirs
}

func enrichedPATH(currentPath string, homes []string, extraDirs []string) string {
	return buildEnrichedPATH(currentPath, standardToolDirs(homes, extraDirs))
}

func standardToolDirs(homes []string, extraDirs []string) []string {
	dirs := make([]string, 0, len(extraDirs)+len(homes)*4+2)
	for _, d := range extraDirs {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	for _, home := range homes {
		if home == "" {
			continue
		}
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, "go", "bin"),
		)
	}
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/usr/local/bin",
	)
	return dirs
}

func fallbackToolEnv(envHome, osHome string) [][2]string {
	if osHome == "" {
		return nil
	}
	cleanOS := filepath.Clean(osHome)
	cleanEnv := ""
	if envHome != "" {
		cleanEnv = filepath.Clean(envHome)
		if canonicalDirKey(cleanEnv) == canonicalDirKey(cleanOS) {
			return nil
		}
	}

	var defaults [][2]string
	envCargo := ""
	if cleanEnv != "" {
		envCargo = filepath.Join(cleanEnv, ".cargo")
	}
	osCargo := filepath.Join(cleanOS, ".cargo")
	if (envCargo == "" || !isExistingDir(envCargo)) && isExistingDir(osCargo) {
		defaults = append(defaults, [2]string{"CARGO_HOME", osCargo})
	}

	envHasRustup := false
	if cleanEnv != "" {
		envHasRustup = hasRustupState(filepath.Join(cleanEnv, ".rustup"))
	}
	osRustup := filepath.Join(cleanOS, ".rustup")
	if !envHasRustup && hasRustupState(osRustup) {
		defaults = append(defaults, [2]string{"RUSTUP_HOME", osRustup})
	}

	return defaults
}

func isExistingDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func hasRustupState(dir string) bool {
	if isExistingDir(filepath.Join(dir, "toolchains")) {
		return true
	}
	st, err := os.Stat(filepath.Join(dir, "settings.toml"))
	return err == nil && !st.IsDir()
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
	return mergeEnrichedEnviron(base, enrichedPath, nil)
}

func mergeEnrichedEnviron(base []string, enrichedPath string, defaults [][2]string) []string {
	out := make([]string, 0, len(base)+1+len(defaults))
	replacedPath := false

	var defaultMap map[string]string
	var hasNonEmpty map[string]bool
	var handled map[string]bool
	if len(defaults) > 0 {
		defaultMap = make(map[string]string, len(defaults))
		hasNonEmpty = make(map[string]bool, len(defaults))
		handled = make(map[string]bool, len(defaults))
		for _, kv := range defaults {
			if kv[0] != "" && kv[1] != "" {
				defaultMap[kv[0]] = kv[1]
			}
		}
		for _, kv := range base {
			if k, v, ok := strings.Cut(kv, "="); ok && v != "" {
				if _, isDef := defaultMap[k]; isDef {
					hasNonEmpty[k] = true
				}
			}
		}
	}

	for _, kv := range base {
		if strings.HasPrefix(kv, "PATH=") {
			if !replacedPath {
				out = append(out, "PATH="+enrichedPath)
				replacedPath = true
			}
			continue
		}
		if len(defaultMap) > 0 {
			if k, _, ok := strings.Cut(kv, "="); ok {
				if defVal, isDef := defaultMap[k]; isDef && !hasNonEmpty[k] {
					if !handled[k] {
						handled[k] = true
						out = append(out, k+"="+defVal)
					}
					continue
				}
			}
		}
		out = append(out, kv)
	}
	if !replacedPath {
		out = append(out, "PATH="+enrichedPath)
	}
	for _, kv := range defaults {
		if kv[0] != "" && kv[1] != "" && !hasNonEmpty[kv[0]] && !handled[kv[0]] {
			handled[kv[0]] = true
			out = append(out, kv[0]+"="+kv[1])
		}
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
