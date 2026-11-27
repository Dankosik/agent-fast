package edit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

const (
	MaxFilesPerCall      = 50
	DefaultVerifyTimeout = 45 * time.Second
	MaxVerifyTimeout     = 120 * time.Second
	DefaultMaxVerify     = 3500
	MaxVerifyBytes       = 7500
)

// Hunk describes one exact text replacement inside a file.
type Hunk struct {
	Target      string `json:"target"`
	Replacement string `json:"replacement"`
	StartLine   int    `json:"startLine,omitempty"`
	EndLine     int    `json:"endLine,omitempty"`
	ReplaceAll  bool   `json:"replaceAll,omitempty"`

	// Soft LLM compatibility aliases (rejected on conflict).
	OldText   *string `json:"oldText,omitempty"`
	OldString *string `json:"old_string,omitempty"`
	NewText   *string `json:"newText,omitempty"`
	NewString *string `json:"new_string,omitempty"`

	hasTarget      bool
	hasReplacement bool
}

// UnmarshalJSON tracks field presence and resolves soft aliases safely.
func (h *Hunk) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	type plain Hunk
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*h = Hunk(p)
	_, h.hasTarget = raw["target"]
	_, h.hasReplacement = raw["replacement"]

	// Resolve target aliases
	targetVal := h.Target
	targetSeen := h.hasTarget
	for _, alias := range []struct {
		name string
		ptr  *string
	}{
		{"oldText", h.OldText},
		{"old_string", h.OldString},
	} {
		if alias.ptr != nil {
			if targetSeen && *alias.ptr != targetVal {
				return fmt.Errorf("conflicting hunk target fields ('target' and %q differ)", alias.name)
			}
			targetVal = *alias.ptr
			targetSeen = true
		}
	}
	h.Target = targetVal
	h.hasTarget = targetSeen

	// Resolve replacement aliases
	replVal := h.Replacement
	replSeen := h.hasReplacement
	for _, alias := range []struct {
		name string
		ptr  *string
	}{
		{"newText", h.NewText},
		{"new_string", h.NewString},
	} {
		if alias.ptr != nil {
			if replSeen && *alias.ptr != replVal {
				return fmt.Errorf("conflicting hunk replacement fields ('replacement' and %q differ)", alias.name)
			}
			replVal = *alias.ptr
			replSeen = true
		}
	}
	h.Replacement = replVal
	h.hasReplacement = replSeen
	return nil
}

// FileEdit targets a single file for hunk edits or creation.
type FileEdit struct {
	Path      string  `json:"path"`
	Hunks     []Hunk  `json:"hunks,omitempty"`
	Create    *string `json:"create,omitempty"`
	Overwrite bool    `json:"overwrite,omitempty"`
}

// VerifySpec defines an optional post-edit verification command.
type VerifySpec struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd,omitempty"`
	TimeoutSec int    `json:"timeoutSec,omitempty"`
}

// Input is the top-level parameter object for apply_edits.
type Input struct {
	Cwd              string          `json:"cwd,omitempty"`
	EditsRaw         json.RawMessage `json:"edits"`
	DryRun           bool            `json:"dryRun,omitempty"`
	BestEffort       bool            `json:"bestEffort,omitempty"`
	VerifyRaw        json.RawMessage `json:"verify,omitempty"`
	VerifyTimeoutSec int             `json:"verifyTimeoutSec,omitempty"`
	MaxVerifyChars   int             `json:"maxVerifyChars,omitempty"`
}

// Result holds the inline-safe summary text and error state.
type Result struct {
	Text    string
	IsError bool
}

type plannedWrite struct {
	absPath        string
	writePath      string
	relPath        string
	existed        bool
	origBytes      []byte
	origMode       os.FileMode
	newBytes       []byte
	hunkCount      int
	lineDelta      int
	created        bool
	noOp           bool
	createdParents []string
}

type matchSpan struct {
	start       int
	end         int
	replacement string
	hunkIndex   int
}

// Run validates, plans, and applies multi-file edits with optional inline verify.
func Run(ctx context.Context, input Input, defaultCwd string) Result {
	edits, err := parseEdits(input.EditsRaw)
	if err != nil {
		return Result{
			Text:    fmt.Sprintf("Error: %v\nExample: {\"edits\":[{\"path\":\"src/a.go\",\"hunks\":[{\"target\":\"old\",\"replacement\":\"new\"}]}]}", err),
			IsError: true,
		}
	}
	if len(edits) == 0 {
		return Result{
			Text:    `Error: 'edits' must be a non-empty array. Example: {"edits":[{"path":"src/a.go","hunks":[{"target":"old","replacement":"new"}]}]}`,
			IsError: true,
		}
	}
	if len(edits) > MaxFilesPerCall {
		return Result{
			Text:    fmt.Sprintf("Error: 'edits' supports at most %d files per call (got %d).", MaxFilesPerCall, len(edits)),
			IsError: true,
		}
	}

	verifySpec, err := parseVerify(input.VerifyRaw, input.VerifyTimeoutSec)
	if err != nil {
		return Result{Text: "Error: " + err.Error(), IsError: true}
	}

	baseCwd, err := resolveBaseCwd(input.Cwd, defaultCwd, edits)
	if err != nil {
		return Result{Text: "Error: " + err.Error(), IsError: true}
	}

	// Check for duplicate file targets in the same call.
	seenPaths := make(map[string]int, len(edits))
	plans := make([]*plannedWrite, 0, len(edits))
	var planErrors []string

	for i, fe := range edits {
		plan, pErr := planFileEdit(fe, baseCwd, seenPaths, i)
		if pErr != nil {
			label := fe.Path
			if label == "" {
				label = fmt.Sprintf("edits[%d]", i)
			}
			planErrors = append(planErrors, fmt.Sprintf("- %s: %v", label, pErr))
			continue
		}
		plans = append(plans, plan)
	}

	if len(planErrors) > 0 && !input.BestEffort {
		msg := fmt.Sprintf("Atomic edit aborted (0 files modified; %d error(s)):\n%s", len(planErrors), strings.Join(planErrors, "\n"))
		return Result{Text: budget.TruncateUTF8(msg, budget.DefaultInlineMaxBytes), IsError: true}
	}

	if input.DryRun {
		var lines []string
		lines = append(lines, fmt.Sprintf("Dry run: %d valid, %d failed (0 files written)", len(plans), len(planErrors)))
		for _, p := range plans {
			lines = append(lines, formatPlanSummary(p))
		}
		if len(planErrors) > 0 {
			lines = append(lines, "Errors:", strings.Join(planErrors, "\n"))
		}
		return Result{
			Text:    budget.TruncateUTF8(strings.Join(lines, "\n"), budget.DefaultInlineMaxBytes),
			IsError: len(planErrors) > 0,
		}
	}

	// Commit phase
	committed := make([]*plannedWrite, 0, len(plans))
	var writeErrors []string
	for _, p := range plans {
		if p.noOp {
			committed = append(committed, p)
			continue
		}
		if err := commitWrite(p); err != nil {
			if !input.BestEffort {
				rollbackWrites(committed)
				msg := fmt.Sprintf("Atomic write failed on %s (%v); rolled back %d file(s).", p.relPath, err, len(committed))
				return Result{Text: budget.TruncateUTF8(msg, budget.DefaultInlineMaxBytes), IsError: true}
			}
			writeErrors = append(writeErrors, fmt.Sprintf("- %s: write failed: %v", p.relPath, err))
			continue
		}
		committed = append(committed, p)
	}

	allErrors := append(planErrors, writeErrors...)
	writtenCount := 0
	noOpCount := 0
	for _, p := range committed {
		if p.noOp {
			noOpCount++
		} else {
			writtenCount++
		}
	}

	var outLines []string
	modeLabel := "Applied"
	if input.BestEffort {
		modeLabel = "Applied (bestEffort)"
	}
	outLines = append(outLines, fmt.Sprintf("%s: %d written, %d unchanged, %d failed", modeLabel, writtenCount, noOpCount, len(allErrors)))
	for _, p := range committed {
		outLines = append(outLines, formatPlanSummary(p))
	}
	if len(allErrors) > 0 {
		outLines = append(outLines, "Errors:")
		outLines = append(outLines, allErrors...)
	}

	editSummary := strings.Join(outLines, "\n")
	verifyFailed := false
	verifyText := ""

	if verifySpec != nil && (len(allErrors) == 0 || (input.BestEffort && len(committed) > 0)) {
		maxVerify := input.MaxVerifyChars
		if maxVerify <= 0 {
			maxVerify = DefaultMaxVerify
		}
		if maxVerify < 300 {
			maxVerify = 300
		}
		if maxVerify > MaxVerifyBytes {
			maxVerify = MaxVerifyBytes
		}
		verifyText, verifyFailed = runVerify(ctx, verifySpec, baseCwd, maxVerify)
	}

	var final string
	if verifyText != "" {
		// Reserve space for verify output while keeping total <= 8800 bytes.
		final = budget.FitSections([]string{editSummary, verifyText}, "\n\n", budget.DefaultInlineMaxBytes, true)
	} else {
		final = budget.TruncateUTF8(editSummary, budget.DefaultInlineMaxBytes)
	}

	return Result{
		Text:    final,
		IsError: len(allErrors) > 0 || verifyFailed,
	}
}

func formatPlanSummary(p *plannedWrite) string {
	switch {
	case p.noOp:
		return fmt.Sprintf("  = %s (unchanged)", p.relPath)
	case p.created:
		return fmt.Sprintf("  + %s (created, %d lines)", p.relPath, countLines(string(p.newBytes)))
	default:
		sign := "+"
		if p.lineDelta < 0 {
			sign = ""
		}
		return fmt.Sprintf("  ~ %s (%d hunk(s), %s%d lines)", p.relPath, p.hunkCount, sign, p.lineDelta)
	}
}

func parseEdits(raw json.RawMessage) ([]FileEdit, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("'edits' is required")
	}
	// Accept JSON-encoded string array for older/quirky LLM hosts.
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return nil, fmt.Errorf("invalid 'edits' string: %w", err)
		}
		trimmed = bytes.TrimSpace([]byte(inner))
	}
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("'edits' must be an array of file edits")
	}
	var edits []FileEdit
	if err := json.Unmarshal(trimmed, &edits); err != nil {
		return nil, fmt.Errorf("invalid 'edits' array: %w", err)
	}
	return edits, nil
}

func parseVerify(raw json.RawMessage, timeoutSec int) (*VerifySpec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var spec VerifySpec
	if trimmed[0] == '"' {
		var cmd string
		if err := json.Unmarshal(trimmed, &cmd); err != nil {
			return nil, fmt.Errorf("invalid 'verify' string: %w", err)
		}
		spec.Command = strings.TrimSpace(cmd)
	} else if trimmed[0] == '{' {
		if err := json.Unmarshal(trimmed, &spec); err != nil {
			return nil, fmt.Errorf("invalid 'verify' object: %w", err)
		}
		spec.Command = strings.TrimSpace(spec.Command)
	} else {
		return nil, errors.New("'verify' must be a command string or object { command, cwd?, timeoutSec? }")
	}
	if spec.Command == "" {
		return nil, nil
	}
	if spec.TimeoutSec <= 0 {
		spec.TimeoutSec = timeoutSec
	}
	return &spec, nil
}

func resolveBaseCwd(explicitCwd, defaultCwd string, edits []FileEdit) (string, error) {
	raw := strings.TrimSpace(explicitCwd)
	if raw == "" {
		raw = strings.TrimSpace(defaultCwd)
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
	// If all edit paths are already absolute, we don't need to block on omitted cwd.
	allAbs := len(edits) > 0
	for _, e := range edits {
		if !filepath.IsAbs(strings.TrimSpace(e.Path)) {
			allAbs = false
			break
		}
	}
	if raw == "" || (snapshot.IsUnsafeWorkspaceDir(raw) && explicitCwd == "") {
		if allAbs {
			return filepath.Dir(edits[0].Path), nil
		}
		return "", errors.New("missing workspace 'cwd' for relative edit paths")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	return abs, nil
}

func planFileEdit(fe FileEdit, baseCwd string, seen map[string]int, idx int) (*plannedWrite, error) {
	rawPath := strings.TrimSpace(fe.Path)
	if rawPath == "" {
		return nil, errors.New("missing 'path'")
	}
	if strings.HasPrefix(rawPath, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			rawPath = filepath.Join(home, rawPath[2:])
		}
	}
	absPath := rawPath
	if !filepath.IsAbs(absPath) {
		absPath = filepath.Join(baseCwd, absPath)
	}
	absPath = filepath.Clean(absPath)

	relPath := rawPath
	if rel, err := filepath.Rel(baseCwd, absPath); err == nil && !strings.HasPrefix(rel, "..") {
		relPath = filepath.ToSlash(rel)
	}

	if prev, dup := seen[absPath]; dup {
		return nil, fmt.Errorf("duplicate file entry (already specified at edits[%d]); merge hunks into one entry", prev)
	}
	seen[absPath] = idx

	hasCreate := fe.Create != nil
	hasHunks := len(fe.Hunks) > 0
	if hasCreate && hasHunks {
		return nil, errors.New("'create' and 'hunks' are mutually exclusive")
	}
	if !hasCreate && !hasHunks {
		return nil, errors.New("must specify either 'hunks' or 'create'")
	}

	writePath := absPath
	var existed bool
	var origMode os.FileMode = 0o644
	var origBytes []byte

	if lst, err := os.Lstat(absPath); err == nil {
		if lst.IsDir() {
			return nil, errors.New("target path is a directory")
		}
		if lst.Mode()&os.ModeSymlink != 0 {
			resolved, rErr := filepath.EvalSymlinks(absPath)
			if rErr != nil {
				return nil, fmt.Errorf("broken symlink: %w", rErr)
			}
			st, sErr := os.Stat(resolved)
			if sErr != nil {
				return nil, sErr
			}
			if st.IsDir() {
				return nil, errors.New("symlink target is a directory")
			}
			writePath = resolved
			origMode = st.Mode().Perm()
		} else {
			origMode = lst.Mode().Perm()
		}
		existed = true
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	if hasCreate {
		if existed {
			if !fe.Overwrite {
				return nil, errors.New("file already exists (pass overwrite: true to replace)")
			}
			// Guard against silently overwriting existing binary or UTF-16 files.
			peek, err := readPrefix(writePath, 8192)
			if err != nil {
				return nil, err
			}
			if isUTF16BOM(peek) || isBinaryBytes(peek) {
				return nil, errors.New("refusing to overwrite existing binary or UTF-16 file")
			}
			origBytes, err = os.ReadFile(writePath)
			if err != nil {
				return nil, err
			}
		}
		newBytes := []byte(*fe.Create)
		return &plannedWrite{
			absPath:   absPath,
			writePath: writePath,
			relPath:   relPath,
			existed:   existed,
			origBytes: origBytes,
			origMode:  origMode,
			newBytes:  newBytes,
			created:   !existed,
			noOp:      existed && bytes.Equal(origBytes, newBytes),
			lineDelta: countLines(*fe.Create) - countLines(string(origBytes)),
		}, nil
	}

	// Hunk edit mode
	if !existed {
		return nil, errors.New("file does not exist (use 'create' to create a new file)")
	}
	raw, err := os.ReadFile(writePath)
	if err != nil {
		return nil, err
	}
	if isUTF16BOM(raw) {
		return nil, errors.New("file appears to be UTF-16 encoded (only UTF-8 text files are supported)")
	}
	if isBinaryBytes(raw) {
		return nil, errors.New("file appears to be binary")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("file is not valid UTF-8 (refusing to corrupt legacy encoding)")
	}

	hasBOM := bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	bodyRaw := raw
	if hasBOM {
		bodyRaw = raw[3:]
	}
	origText := string(bodyRaw)
	defaultCRLF := detectMajorityCRLF(origText)

	// Normalize to LF for matching while mapping offsets back to origText byte offsets.
	normText, normToOrig := normalizeLFWithMap(origText)
	lineStarts := computeLineStarts(normText)

	spans := make([]matchSpan, 0, len(fe.Hunks))
	for hi, h := range fe.Hunks {
		if !h.hasTarget || h.Target == "" {
			return nil, fmt.Errorf("hunk[%d]: non-empty 'target' is required", hi)
		}
		if !h.hasReplacement {
			return nil, fmt.Errorf("hunk[%d]: 'replacement' is required (use \"\" to delete)", hi)
		}

		winStart, winEnd, err := lineWindowOffsets(normText, lineStarts, h.StartLine, h.EndLine)
		if err != nil {
			return nil, fmt.Errorf("hunk[%d]: %w", hi, err)
		}

		normTarget := strings.ReplaceAll(h.Target, "\r\n", "\n")
		normRepl := strings.ReplaceAll(h.Replacement, "\r\n", "\n")
		matches := findAllOccurrences(normText[winStart:winEnd], normTarget, winStart)

		if len(matches) == 0 {
			hint := buildClosestLineHint(normText, lineStarts, normTarget, h.StartLine, h.EndLine)
			if hint != "" {
				return nil, fmt.Errorf("hunk[%d]: target not found.\n%s", hi, hint)
			}
			return nil, fmt.Errorf("hunk[%d]: target not found", hi)
		}

		if len(matches) > 1 && !h.ReplaceAll {
			locs := make([]string, 0, min(6, len(matches)))
			for _, m := range matches[:min(6, len(matches))] {
				locs = append(locs, fmt.Sprintf("L%d", offsetToLine(lineStarts, m)))
			}
			more := ""
			if len(matches) > 6 {
				more = fmt.Sprintf(" (+%d more)", len(matches)-6)
			}
			return nil, fmt.Errorf("hunk[%d]: target matched %d times (%s%s); pass startLine/endLine or replaceAll: true", hi, len(matches), strings.Join(locs, ", "), more)
		}

		for _, m := range matches {
			origStart := normToOrig[m]
			origEnd := normToOrig[m+len(normTarget)]
			spanOrig := origText[origStart:origEnd]

			useCRLF := defaultCRLF
			if strings.Contains(spanOrig, "\r\n") {
				useCRLF = true
			} else if strings.Contains(spanOrig, "\n") {
				useCRLF = false
			}
			finalRepl := normRepl
			if useCRLF {
				finalRepl = strings.ReplaceAll(normRepl, "\n", "\r\n")
			}

			spans = append(spans, matchSpan{
				start:       origStart,
				end:         origEnd,
				replacement: finalRepl,
				hunkIndex:   hi,
			})
		}
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end < spans[j].end
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return nil, fmt.Errorf("overlapping hunks (hunk[%d] and hunk[%d])", spans[i-1].hunkIndex, spans[i].hunkIndex)
		}
	}

	var rebuilt strings.Builder
	rebuilt.Grow(len(origText) + 64)
	cursor := 0
	for _, sp := range spans {
		rebuilt.WriteString(origText[cursor:sp.start])
		rebuilt.WriteString(sp.replacement)
		cursor = sp.end
	}
	rebuilt.WriteString(origText[cursor:])

	var newBytes []byte
	if hasBOM {
		newBytes = append([]byte{0xEF, 0xBB, 0xBF}, rebuilt.String()...)
	} else {
		newBytes = []byte(rebuilt.String())
	}

	return &plannedWrite{
		absPath:   absPath,
		writePath: writePath,
		relPath:   relPath,
		existed:   true,
		origBytes: raw,
		origMode:  origMode,
		newBytes:  newBytes,
		hunkCount: len(fe.Hunks),
		lineDelta: countLines(rebuilt.String()) - countLines(origText),
		noOp:      bytes.Equal(raw, newBytes),
	}, nil
}

func commitWrite(p *plannedWrite) error {
	dir := filepath.Dir(p.writePath)
	createdDirs, err := mkdirAllTrack(dir)
	if err != nil {
		return err
	}
	p.createdParents = createdDirs

	// Short random temp name in same directory for atomic rename (avoids ENAMETOOLONG on long names).
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := filepath.Join(dir, ".af-"+hex.EncodeToString(rnd[:])+".tmp")

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, p.origMode)
	if err != nil {
		cleanupCreatedDirs(createdDirs)
		return err
	}
	if _, err := f.Write(p.newBytes); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		cleanupCreatedDirs(createdDirs)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		cleanupCreatedDirs(createdDirs)
		return err
	}
	// Preserve permissions explicitly regardless of umask.
	_ = os.Chmod(tmpPath, p.origMode)

	if err := os.Rename(tmpPath, p.writePath); err != nil {
		_ = os.Remove(tmpPath)
		cleanupCreatedDirs(createdDirs)
		return err
	}
	return nil
}

func rollbackWrites(committed []*plannedWrite) {
	for i := len(committed) - 1; i >= 0; i-- {
		p := committed[i]
		if p.noOp {
			continue
		}
		if p.existed {
			_ = os.WriteFile(p.writePath, p.origBytes, p.origMode)
		} else {
			_ = os.Remove(p.writePath)
			cleanupCreatedDirs(p.createdParents)
		}
	}
}

func mkdirAllTrack(dir string) ([]string, error) {
	var missing []string
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Stat(cur); err == nil {
			break
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if len(missing) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return missing, nil
}

func cleanupCreatedDirs(dirs []string) {
	// dirs is ordered deepest-first
	for _, d := range dirs {
		_ = os.Remove(d)
	}
}

func runVerify(ctx context.Context, spec *VerifySpec, baseCwd string, maxBytes int) (string, bool) {
	timeout := DefaultVerifyTimeout
	if spec.TimeoutSec > 0 {
		timeout = time.Duration(spec.TimeoutSec) * time.Second
		if timeout > MaxVerifyTimeout {
			timeout = MaxVerifyTimeout
		}
	}
	runDir := baseCwd
	if strings.TrimSpace(spec.Cwd) != "" {
		if filepath.IsAbs(spec.Cwd) {
			runDir = spec.Cwd
		} else {
			runDir = filepath.Join(baseCwd, spec.Cwd)
		}
	}

	vCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(vCtx, "sh", "-c", spec.Command)
	cmd.Dir = runDir
	cmd.Env = budget.EnrichedEnviron()
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined

	err := cmd.Run()
	elapsed := time.Since(start).Round(10 * time.Millisecond)
	output := budget.NormalizeTerminalOutput(combined.String())

	if err == nil {
		return fmt.Sprintf("Verify [PASS] (%s): %s", elapsed, spec.Command), false
	}

	label := "FAIL"
	if errors.Is(vCtx.Err(), context.DeadlineExceeded) {
		label = "TIMEOUT"
	} else {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			label = fmt.Sprintf("FAIL exit=%d", exitErr.ExitCode())
		}
	}

	header := fmt.Sprintf("Verify [%s] (%s): %s", label, elapsed, spec.Command)
	if output == "" {
		return header + "\n" + err.Error(), true
	}
	bodyBudget := max(120, maxBytes-len(header)-1)
	return header + "\n" + budget.TruncateHeadTailUTF8(output, bodyBudget), true
}

// --- Text / line / encoding helpers ---

func readPrefix(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	k, err := f.Read(buf)
	if err != nil && k == 0 {
		return nil, err
	}
	return buf[:k], nil
}

func isUTF16BOM(b []byte) bool {
	return len(b) >= 2 && ((b[0] == 0xFF && b[1] == 0xFE) || (b[0] == 0xFE && b[1] == 0xFF))
}

func isBinaryBytes(b []byte) bool {
	n := min(8192, len(b))
	for i := 0; i < n; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}

func detectMajorityCRLF(s string) bool {
	crlf := strings.Count(s, "\r\n")
	lf := strings.Count(s, "\n") - crlf
	return crlf > 0 && crlf >= lf
}

// normalizeLFWithMap converts \r\n to \n and returns normToOrig where
// normToOrig[i] is the byte offset in orig corresponding to byte offset i in norm.
// For a CRLF pair at orig[k..k+1], the normalized '\n' maps to k (the start of '\r\n'),
// so spans ending right before a newline preserve the trailing '\r\n' intact.
func normalizeLFWithMap(orig string) (string, []int) {
	norm := make([]byte, 0, len(orig))
	mapping := make([]int, 0, len(orig)+1)
	for i := 0; i < len(orig); i++ {
		if orig[i] == '\r' && i+1 < len(orig) && orig[i+1] == '\n' {
			mapping = append(mapping, i)
			norm = append(norm, '\n')
			i++
			continue
		}
		mapping = append(mapping, i)
		norm = append(norm, orig[i])
	}
	mapping = append(mapping, len(orig))
	return string(norm), mapping
}

func computeLineStarts(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func offsetToLine(lineStarts []int, offset int) int {
	idx := sort.Search(len(lineStarts), func(i int) bool {
		return lineStarts[i] > offset
	})
	if idx <= 0 {
		return 1
	}
	return idx
}

func lineWindowOffsets(text string, lineStarts []int, startLine, endLine int) (int, int, error) {
	totalLines := len(lineStarts)
	sLine := 1
	if startLine > 0 {
		sLine = startLine
	} else if startLine < 0 {
		return 0, 0, fmt.Errorf("invalid startLine %d", startLine)
	}
	eLine := totalLines
	if endLine > 0 {
		eLine = min(totalLines, endLine)
	} else if endLine < 0 {
		return 0, 0, fmt.Errorf("invalid endLine %d", endLine)
	}
	if sLine > totalLines {
		return len(text), len(text), nil
	}
	if eLine < sLine {
		return 0, 0, fmt.Errorf("startLine (%d) > endLine (%d)", sLine, eLine)
	}
	wStart := lineStarts[sLine-1]
	wEnd := len(text)
	if eLine < totalLines {
		wEnd = lineStarts[eLine]
	}
	return wStart, wEnd, nil
}

func findAllOccurrences(haystack, needle string, baseOffset int) []int {
	var hits []int
	pos := 0
	for {
		idx := strings.Index(haystack[pos:], needle)
		if idx < 0 {
			break
		}
		hits = append(hits, baseOffset+pos+idx)
		pos += idx + len(needle)
		if pos > len(haystack) {
			break
		}
	}
	return hits
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func buildClosestLineHint(normText string, lineStarts []int, target string, startLine, endLine int) string {
	lines := strings.Split(normText, "\n")
	if len(lines) == 0 {
		return ""
	}
	targetLines := strings.Split(strings.TrimSpace(target), "\n")
	anchor := ""
	for _, tl := range targetLines {
		if trimmed := strings.TrimSpace(tl); len(trimmed) > len(anchor) {
			anchor = trimmed
		}
	}
	if anchor == "" {
		return ""
	}
	anchorTokens := tokenizeWords(anchor)
	if len(anchorTokens) == 0 {
		return ""
	}

	bestLine := -1
	bestScore := 0
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		score := 0
		if strings.Contains(t, anchor) || strings.Contains(anchor, t) && len(t) >= 6 {
			score += 50
		}
		for _, tok := range anchorTokens {
			if strings.Contains(t, tok) {
				score += len(tok)
			}
		}
		if startLine > 0 && endLine > 0 && (i+1 < startLine || i+1 > endLine) {
			// Still search outside window in case of drifted line numbers, slight penalty.
			score = (score * 8) / 10
		}
		if score > bestScore {
			bestScore = score
			bestLine = i
		}
	}

	if bestLine < 0 || bestScore < 4 {
		return ""
	}
	lo := max(0, bestLine-1)
	hi := min(len(lines)-1, bestLine+2)
	var b strings.Builder
	fmt.Fprintf(&b, "  closest match near L%d:", bestLine+1)
	for i := lo; i <= hi; i++ {
		snippet := lines[i]
		if len(snippet) > 120 {
			snippet = budget.SliceUTF8Bytes(snippet, 117) + "..."
		}
		fmt.Fprintf(&b, "\n    L%d: %s", i+1, snippet)
	}
	return b.String()
}

func tokenizeWords(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	})
	seen := make(map[string]struct{}, len(fields))
	var out []string
	for _, f := range fields {
		if len(f) < 3 {
			continue
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out
}
