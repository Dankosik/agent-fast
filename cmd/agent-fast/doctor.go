package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

func cmdDoctor(args []string) int {
	return runDoctorHomes(args, resolveDoctorHomes(), os.Stdout, os.Stderr)
}

func resolveDoctorHomes() []string {
	var homes []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		key := canonicalDoctorPath(s)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		homes = append(homes, filepath.Clean(s))
	}
	if h, err := os.UserHomeDir(); err == nil {
		add(h)
	}
	if u, err := user.Current(); err == nil && u != nil {
		add(u.HomeDir)
	}
	return homes
}

func runDoctor(args []string, homeDir string, stdout, stderr io.Writer) int {
	var homes []string
	if strings.TrimSpace(homeDir) != "" {
		homes = []string{homeDir}
	}
	return runDoctorHomes(args, homes, stdout, stderr)
}

func runDoctorHomes(args []string, homeDirs []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cwdFlag := fs.String("cwd", "", "Workspace directory to inspect (default: current working directory)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}

	binPath := resolveBinaryPath("")
	fmt.Fprintf(stdout, "agent-fast doctor (version %s)\n", Version)
	fmt.Fprintf(stdout, "  binary : %s\n", binPath)
	fmt.Fprintf(stdout, "  cwd    : %s\n", cwd)

	warnings := 0
	warn := func(msg string) {
		warnings++
		fmt.Fprintf(stdout, "  WARN   : %s\n", msg)
	}

	// 1. Live snapshot health, latency, size budget, and determinism check.
	fmt.Fprintln(stdout, "\nSnapshot check:")
	if snapshot.IsUnsafeWorkspaceDir(cwd) {
		fmt.Fprintln(stdout, "  status : skipped (unsafe broad directory such as $HOME or /)")
	} else {
		opts := snapshot.DefaultOptions()
		opts.Agent = snapshot.AgentPlain
		start := time.Now()
		snap1 := snapshot.Build(context.Background(), cwd, opts)
		elapsed := time.Since(start)
		snap2 := snapshot.Build(context.Background(), cwd, opts)

		compactOpts := opts
		compactOpts.Compact = true
		compactSnap := snapshot.Build(context.Background(), cwd, compactOpts)

		pcOpts := opts
		pcOpts.PostCompact = true
		pcSnap := snapshot.Build(context.Background(), cwd, pcOpts)

		det := "ok"
		if snap1 != snap2 {
			det = "MISMATCH"
			warn("snapshot output was not byte-for-byte deterministic across two immediate runs")
		}
		fmt.Fprintf(stdout, "  full        : %d / %d B (%s, determinism: %s)\n",
			len(snap1), budget.DefaultSnapshotMaxBytes, elapsed.Round(100*time.Microsecond), det)
		fmt.Fprintf(stdout, "  post-compact: %d / %d B\n", len(pcSnap), budget.DefaultSnapshotMaxBytes)
		fmt.Fprintf(stdout, "  compact     : %d / %d B\n", len(compactSnap), snapshot.DefaultCompactMaxBytes)
		if len(snap1) > 8000 {
			warn(fmt.Sprintf("snapshot size (%d B) approaches Claude Code's 10,000-char hook truncation limit", len(snap1)))
		}
	}

	// 2. Read-only hook configuration audit across supported coding agents.
	fmt.Fprintln(stdout, "\nAgent hook audit:")
	auditTargets := []struct {
		name           string
		kind           string // "hooks-json", "cursor", "agy", "opencode"
		paths          []string
		checkRes       bool
		recMatcher     string
		forbidSubagent bool
	}{
		{
			name:       "Claude Code",
			kind:       "hooks-json",
			paths:      doctorPaths(homeDirs, cwd, filepath.Join(".claude", "settings.json")),
			checkRes:   true,
			recMatcher: "startup|clear|compact",
		},
		{
			name:           "Codex CLI",
			kind:           "hooks-json",
			paths:          doctorPaths(homeDirs, cwd, filepath.Join(".codex", "hooks.json")),
			checkRes:       true,
			recMatcher:     "startup|clear|compact",
			forbidSubagent: true,
		},
		{
			name:  "Cursor",
			kind:  "cursor",
			paths: doctorPaths(homeDirs, cwd, filepath.Join(".cursor", "hooks.json")),
		},
		{
			name:       "Gemini CLI",
			kind:       "hooks-json",
			paths:      doctorPaths(homeDirs, cwd, filepath.Join(".gemini", "settings.json")),
			checkRes:   true,
			recMatcher: "startup|clear",
		},
		{
			name:  "Antigravity",
			kind:  "agy",
			paths: firstExistingInHomes(homeDirs, ".gemini", "config", "plugins", "agent-fast", "hooks.json"),
		},
		{
			name:       "Qwen Code",
			kind:       "hooks-json",
			paths:      doctorPaths(homeDirs, cwd, filepath.Join(".qwen", "settings.json")),
			checkRes:   true,
			recMatcher: "startup|clear|compact",
		},
		{
			name:  "OpenCode",
			kind:  "opencode",
			paths: firstExistingInHomes(homeDirs, ".config", "opencode", "plugins", "agent-fast-snapshot.js"),
		},
	}

	configuredCount := 0
	for _, target := range auditTargets {
		res := auditAgentConfigs(target.kind, target.paths, target.checkRes, target.recMatcher, target.forbidSubagent)
		if !res.found {
			fmt.Fprintf(stdout, "  %-12s : not configured\n", target.name)
			continue
		}
		configuredCount++
		if len(res.issues) == 0 {
			fmt.Fprintf(stdout, "  %-12s : ok (%s)\n", target.name, strings.Join(res.locations, ", "))
		} else {
			fmt.Fprintf(stdout, "  %-12s : %d warning(s) (%s)\n", target.name, len(res.issues), strings.Join(res.locations, ", "))
			for _, iss := range res.issues {
				warn(fmt.Sprintf("%s: %s", target.name, iss))
			}
		}
	}

	fmt.Fprintln(stdout)
	if warnings == 0 {
		fmt.Fprintf(stdout, "Summary: OK (%d configured agent(s), 0 warnings)\n", configuredCount)
		return 0
	}
	fmt.Fprintf(stdout, "Summary: %d warning(s) across %d configured agent(s)\n", warnings, configuredCount)
	return 1
}

type auditResult struct {
	found     bool
	locations []string
	issues    []string
}

func doctorPaths(homeDirs []string, cwd, rel string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(p string) {
		if p == "" {
			return
		}
		key := canonicalDoctorPath(p)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, filepath.Clean(p))
	}
	for _, p := range firstExistingInHomes(homeDirs, rel) {
		add(p)
	}
	if cwd != "" {
		add(filepath.Join(cwd, rel))
	}
	return out
}

func firstExistingInHomes(homeDirs []string, parts ...string) []string {
	for _, base := range homeDirs {
		if strings.TrimSpace(base) == "" {
			continue
		}
		p := filepath.Join(append([]string{base}, parts...)...)
		if _, err := os.Stat(p); err == nil {
			return []string{filepath.Clean(p)}
		}
	}
	return nil
}

func canonicalDoctorPath(p string) string {
	clean := filepath.Clean(p)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = filepath.Clean(resolved)
	}
	return clean
}

func auditAgentConfigs(kind string, paths []string, checkResumeMatcher bool, recMatcher string, forbidSubagent bool) auditResult {
	var res auditResult
	sessionHits := 0

	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		switch kind {
		case "opencode":
			text := string(raw)
			if !strings.Contains(text, "agent-fast") {
				continue
			}
			res.found = true
			res.locations = append(res.locations, p)
			sessionHits++
			if bin := extractJSConstBin(text); bin != "" {
				if msg := checkBinaryExecutable(bin); msg != "" {
					res.issues = append(res.issues, msg)
				}
			}
		case "agy":
			var doc map[string]struct {
				Enabled      bool `json:"enabled"`
				SessionStart []struct {
					Command string `json:"command"`
				} `json:"SessionStart"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				continue
			}
			fileHit := false
			for name, spec := range doc {
				for _, h := range spec.SessionStart {
					if !strings.Contains(h.Command, "agent-fast") {
						continue
					}
					fileHit = true
					sessionHits++
					if !spec.Enabled {
						res.issues = append(res.issues, fmt.Sprintf("plugin hook %q is disabled (enabled: false) in %s", name, p))
					}
					if msg := checkCommandBinary(h.Command); msg != "" {
						res.issues = append(res.issues, msg)
					}
				}
			}
			if fileHit {
				res.found = true
				res.locations = append(res.locations, p)
			}
		case "cursor":
			var doc struct {
				Hooks map[string][]struct {
					Command string `json:"command"`
				} `json:"hooks"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				continue
			}
			fileHit := false
			for _, h := range doc.Hooks["sessionStart"] {
				if strings.Contains(h.Command, "agent-fast") {
					fileHit = true
					sessionHits++
					if msg := checkCommandBinary(h.Command); msg != "" {
						res.issues = append(res.issues, msg)
					}
				}
			}
			for _, h := range doc.Hooks["subagentStart"] {
				if strings.Contains(h.Command, "agent-fast") {
					fileHit = true
					res.issues = append(res.issues, fmt.Sprintf("subagentStart in %s is a permission gate (allow/deny), not context injection (remove subagentStart)", p))
					if msg := checkCommandBinary(h.Command); msg != "" {
						res.issues = append(res.issues, msg)
					}
				}
			}
			if fileHit {
				res.found = true
				res.locations = append(res.locations, p)
			}
		case "hooks-json":
			var doc struct {
				Hooks map[string][]struct {
					Matcher string `json:"matcher"`
					Hooks   []struct {
						Command string `json:"command"`
					} `json:"hooks"`
				} `json:"hooks"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				continue
			}
			fileHit := false
			for _, group := range doc.Hooks["SessionStart"] {
				for _, h := range group.Hooks {
					if !strings.Contains(h.Command, "agent-fast") {
						continue
					}
					fileHit = true
					sessionHits++
					if checkResumeMatcher && matcherIncludesResume(group.Matcher) {
						res.issues = append(res.issues, fmt.Sprintf("SessionStart matcher %q in %s fires on resume (prefer %q)", group.Matcher, p, recMatcher))
					}
					if msg := checkCommandBinary(h.Command); msg != "" {
						res.issues = append(res.issues, msg)
					}
				}
			}
			for _, group := range doc.Hooks["SubagentStart"] {
				for _, h := range group.Hooks {
					if !strings.Contains(h.Command, "agent-fast") {
						continue
					}
					fileHit = true
					if forbidSubagent {
						res.issues = append(res.issues, fmt.Sprintf("SubagentStart in %s can bust Codex ~40K sibling prefix cache (remove SubagentStart)", p))
					}
					if msg := checkCommandBinary(h.Command); msg != "" {
						res.issues = append(res.issues, msg)
					}
				}
			}
			for _, extraEvent := range []string{"PostCompact", "CwdChanged"} {
				for _, group := range doc.Hooks[extraEvent] {
					for _, h := range group.Hooks {
						if !strings.Contains(h.Command, "agent-fast") {
							continue
						}
						fileHit = true
						if msg := checkCommandBinary(h.Command); msg != "" {
							res.issues = append(res.issues, msg)
						}
					}
				}
			}
			if fileHit {
				res.found = true
				res.locations = append(res.locations, p)
			}
		}
	}

	if sessionHits > 1 {
		res.issues = append(res.issues, fmt.Sprintf("duplicate SessionStart hooks detected (%d entries) — risk of double-firing", sessionHits))
	}
	return res
}

func matcherIncludesResume(matcher string) bool {
	m := strings.ToLower(strings.TrimSpace(matcher))
	if m == "" || m == "*" || m == ".*" {
		return true
	}
	for _, part := range strings.Split(m, "|") {
		if strings.TrimSpace(part) == "resume" {
			return true
		}
	}
	return false
}

func checkCommandBinary(cmd string) string {
	bin := extractLeadingCommandBinary(cmd)
	if bin == "" || !filepath.IsAbs(bin) {
		return ""
	}
	return checkBinaryExecutable(bin)
}

func extractLeadingCommandBinary(cmd string) string {
	s := strings.TrimSpace(cmd)
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '\'' {
		q := s[0]
		for i := 1; i < len(s); i++ {
			if q == '"' && s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == q {
				return s[1:i]
			}
		}
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func extractJSConstBin(text string) string {
	const pref = "const BIN = "
	idx := strings.Index(text, pref)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(pref):]
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		rest = rest[:end]
	}
	rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ";"))
	var bin string
	if err := json.Unmarshal([]byte(rest), &bin); err != nil {
		return ""
	}
	return bin
}

func checkBinaryExecutable(bin string) string {
	st, err := os.Stat(bin)
	if err != nil {
		return fmt.Sprintf("configured binary not found: %s", bin)
	}
	if st.IsDir() {
		return fmt.Sprintf("configured binary path is a directory: %s", bin)
	}
	if st.Mode().Perm()&0o111 == 0 {
		return fmt.Sprintf("configured binary is not executable: %s", bin)
	}
	return ""
}
