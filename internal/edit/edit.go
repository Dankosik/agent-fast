package edit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

const (
	MaxFilesPerCall      = 50
	DefaultVerifyTimeout = 45 * time.Second
	MaxVerifyTimeout     = 120 * time.Second
	MinVerifyBytes       = 300
	DefaultMaxVerify     = 6500
	MaxVerifyBytes       = 7500

	bestEffortBatchHint = "Hint: retry with bestEffort: true to commit valid files in >=3-file batches."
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
		header := fmt.Sprintf("Atomic edit aborted (0 files modified; %d error(s)):", len(planErrors))
		if len(edits) >= 3 {
			header += "\n" + bestEffortBatchHint
		}
		msg := header + "\n" + strings.Join(planErrors, "\n")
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
				if len(edits) >= 3 {
					msg += "\n" + bestEffortBatchHint
				}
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
		maxVerify := clampMaxVerifyChars(input.MaxVerifyChars)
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

func clampMaxVerifyChars(maxVerify int) int {
	if maxVerify <= 0 {
		return DefaultMaxVerify
	}
	if maxVerify < MinVerifyBytes {
		return MinVerifyBytes
	}
	if maxVerify > MaxVerifyBytes {
		return MaxVerifyBytes
	}
	return maxVerify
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
