package snapshot

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Dankosik/agent-fast/internal/budget"
)

const (
	claudeEnvStartMarker = "# agent-fast:env:start"
	claudeEnvEndMarker   = "# agent-fast:env:end"
)

// BuildExportEnv computes deterministic, zero-token shell environment defaults
// for a workspace: enriched user tool PATH (plus repo .venv/bin or venv/bin if
// present), VIRTUAL_ENV when unset, isolated-$HOME CARGO_HOME/RUSTUP_HOME
// fallbacks, and non-interactive pager/color guards (GIT_PAGER, PAGER, NO_COLOR)
// when unset. Never reads .env files or executes repo scripts.
func BuildExportEnv(workspaceDir string) map[string]string {
	return buildExportEnvWithLookup(workspaceDir, os.LookupEnv, budget.EnrichedPATH(), budget.FallbackToolEnv())
}

func buildExportEnvWithLookup(
	workspaceDir string,
	lookup func(string) (string, bool),
	baseEnrichedPATH string,
	fallbackDefaults [][2]string,
) map[string]string {
	env := make(map[string]string, 8)

	venvDir, venvBin := detectRepoVenv(workspaceDir)
	pathVal := baseEnrichedPATH
	if venvBin != "" && isSafeEnvValue(venvBin) {
		pathVal = prependPathDir(venvBin, pathVal)
	}
	if curPath, _ := lookup("PATH"); pathVal != "" && pathVal != curPath && isSafeEnvValue(pathVal) {
		env["PATH"] = pathVal
	}

	if venvDir != "" && isSafeEnvValue(venvDir) {
		if cur, ok := lookup("VIRTUAL_ENV"); !ok || strings.TrimSpace(cur) == "" {
			env["VIRTUAL_ENV"] = venvDir
		}
	}

	for _, kv := range fallbackDefaults {
		if kv[0] == "" || kv[1] == "" || !isSafeEnvValue(kv[1]) {
			continue
		}
		if cur, ok := lookup(kv[0]); !ok || strings.TrimSpace(cur) == "" {
			env[kv[0]] = kv[1]
		}
	}

	for _, kv := range [][2]string{
		{"GIT_PAGER", "cat"},
		{"PAGER", "cat"},
		{"NO_COLOR", "1"},
	} {
		if cur, ok := lookup(kv[0]); !ok || strings.TrimSpace(cur) == "" {
			env[kv[0]] = kv[1]
		}
	}

	if len(env) == 0 {
		return nil
	}
	return env
}

// WriteClaudeEnvFile idempotently appends POSIX-quoted export statements for env
// to path (e.g. $CLAUDE_ENV_FILE). If the agent-fast marker block is already
// present in the file, WriteClaudeEnvFile is a no-op so repeated SessionStart
// invocations never cause unbounded env file growth.
func WriteClaudeEnvFile(path string, env map[string]string) error {
	path = strings.TrimSpace(path)
	if path == "" || len(env) == 0 {
		return nil
	}
	needsLeadingNewline := false
	if existing, err := os.ReadFile(path); err == nil {
		if strings.Contains(string(existing), claudeEnvStartMarker) {
			return nil
		}
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			needsLeadingNewline = true
		}
	}

	keys := make([]string, 0, len(env))
	for k := range env {
		if isValidEnvKey(k) && isSafeEnvValue(env[k]) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)

	var b strings.Builder
	if needsLeadingNewline {
		b.WriteByte('\n')
	}
	b.WriteString(claudeEnvStartMarker)
	b.WriteByte('\n')
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, posixSingleQuote(env[k]))
	}
	b.WriteString(claudeEnvEndMarker)
	b.WriteByte('\n')

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(b.String())
	return err
}

func detectRepoVenv(workspaceDir string) (venvDir, binDir string) {
	if strings.TrimSpace(workspaceDir) == "" {
		return "", ""
	}
	absDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", ""
	}
	for _, name := range []string{".venv", "venv"} {
		cand := filepath.Join(absDir, name)
		bin := filepath.Join(cand, "bin")
		if st, err := os.Stat(bin); err == nil && st.IsDir() {
			return cand, bin
		}
		scripts := filepath.Join(cand, "Scripts")
		if st, err := os.Stat(scripts); err == nil && st.IsDir() {
			return cand, scripts
		}
	}
	return "", ""
}

func prependPathDir(dir, pathEnv string) string {
	cleanDir := filepath.Clean(dir)
	parts := filepath.SplitList(pathEnv)
	out := make([]string, 0, len(parts)+1)
	out = append(out, cleanDir)
	for _, p := range parts {
		if p == "" || filepath.Clean(p) == cleanDir {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func isSafeEnvValue(v string) bool {
	return !strings.ContainsAny(v, "\x00\r\n")
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
