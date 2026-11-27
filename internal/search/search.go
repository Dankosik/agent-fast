package search

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
	"github.com/Dankosik/agent-fast/internal/snapshot"
)

const (
	MaxQueries      = 20
	MaxResultsLimit = 200
	DefaultMaxRes   = 40
	MaxContextLines = 10
	DefaultTimeout  = 45 * time.Second
	MaxWalkFiles    = 50000
)

// Query describes a single search operation inside a batch_search call.
type Query struct {
	Type          string `json:"type"`
	Pattern       string `json:"pattern"`
	Path          string `json:"path,omitempty"`
	Glob          string `json:"glob,omitempty"`
	FileType      string `json:"fileType,omitempty"`
	Multiline     bool   `json:"multiline,omitempty"`
	OutputMode    string `json:"outputMode,omitempty"` // content | files_with_matches | count
	SortBy        string `json:"sortBy,omitempty"`     // path | mtime
	CaseSensitive *bool  `json:"caseSensitive,omitempty"`
	ContextLines  int    `json:"contextLines,omitempty"`
	MaxResults    int    `json:"maxResults,omitempty"`
}

// Input is the top-level parameter object for batch_search.
type Input struct {
	Cwd      string  `json:"cwd,omitempty"`
	Queries  []Query `json:"queries"`
	MaxChars int     `json:"maxChars,omitempty"`
}

// Result holds the formatted inline-safe output and error flag.
type Result struct {
	Text    string
	IsError bool
}

// Run executes up to 20 search queries concurrently and returns a single
// UTF-8 byte-capped response.
func Run(ctx context.Context, input Input, defaultCwd string) Result {
	if len(input.Queries) == 0 {
		return Result{
			Text:    `Error: 'queries' must be a non-empty array. Example: {"queries":[{"type":"text","pattern":"foo"}]}`,
			IsError: true,
		}
	}
	if len(input.Queries) > MaxQueries {
		return Result{
			Text:    fmt.Sprintf("Error: 'queries' supports at most %d queries per call (got %d).", MaxQueries, len(input.Queries)),
			IsError: true,
		}
	}

	baseCwd, err := resolveBaseCwd(input.Cwd, defaultCwd)
	if err != nil {
		return Result{Text: "Error: " + err.Error(), IsError: true}
	}

	maxBytes := input.MaxChars
	if maxBytes <= 0 {
		maxBytes = budget.DefaultInlineMaxBytes
	}
	if maxBytes < 500 {
		maxBytes = 500
	}
	if maxBytes > budget.DefaultInlineMaxBytes {
		maxBytes = budget.DefaultInlineMaxBytes
	}

	callCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	outputs := make([]queryOutput, len(input.Queries))

	workers := min(8, len(input.Queries))
	jobs := make(chan int, len(input.Queries))
	for i := range input.Queries {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				outputs[idx] = runSingleQuery(callCtx, idx+1, input.Queries[idx], baseCwd)
			}
		}()
	}
	wg.Wait()

	allFailed := true
	for _, out := range outputs {
		if !out.isErr {
			allFailed = false
			break
		}
	}

	return Result{
		Text:    fitQueryOutputs(outputs, maxBytes),
		IsError: allFailed,
	}
}

type queryOutput struct {
	header    string
	body      string
	isErr     bool
	isGitDiff bool
}

func fitQueryOutputs(outputs []queryOutput, maxBytes int) string {
	if len(outputs) == 0 || maxBytes <= 0 {
		return ""
	}
	const sep = "\n\n"
	fullSections := make([]string, len(outputs))
	sizes := make([]int, len(outputs))
	for i, out := range outputs {
		full := out.header + "\n" + out.body
		fullSections[i] = full
		sizes[i] = len(full)
	}

	sepBytes := len(sep) * (len(outputs) - 1)
	avail := maxBytes - sepBytes
	if avail <= 0 {
		return budget.TruncateUTF8(strings.Join(fullSections, sep), maxBytes)
	}

	budgets := budget.WaterFillBudgets(sizes, avail)
	fitted := make([]string, len(outputs))
	for i, out := range outputs {
		secBudget := budgets[i]
		if len(fullSections[i]) <= secBudget {
			fitted[i] = fullSections[i]
			continue
		}
		if out.isGitDiff {
			bodyBudget := secBudget - len(out.header) - 1
			if bodyBudget > 0 {
				fitted[i] = out.header + "\n" + compactGitDiff(out.body, bodyBudget)
				continue
			}
		}
		fitted[i] = budget.TruncateUTF8(fullSections[i], secBudget)
	}

	joined := strings.Join(fitted, sep)
	if len(joined) > maxBytes {
		return budget.TruncateUTF8(joined, maxBytes)
	}
	return joined
}

func resolveBaseCwd(explicitCwd, defaultCwd string) (string, error) {
	raw := strings.TrimSpace(explicitCwd)
	if raw == "" {
		raw = strings.TrimSpace(defaultCwd)
		if raw == "" || snapshot.IsUnsafeWorkspaceDir(raw) {
			return "", errors.New("missing workspace 'cwd' (refusing to scan $HOME or / without explicit cwd)")
		}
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
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("invalid cwd %q: %w", raw, err)
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("cwd does not exist or is not a directory: %s", abs)
	}
	return abs, nil
}

func resolveQueryTarget(baseCwd, relOrAbs string) (string, error) {
	p := strings.TrimSpace(relOrAbs)
	if p == "" {
		return baseCwd, nil
	}
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				p = home
			} else {
				p = filepath.Join(home, p[2:])
			}
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseCwd, p)
	}
	p = filepath.Clean(p)
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("path not found: %s", p)
	}
	return p, nil
}

func runSingleQuery(ctx context.Context, num int, q Query, baseCwd string) queryOutput {
	qType := strings.ToLower(strings.TrimSpace(q.Type))
	if qType == "" {
		qType = "text"
	}
	if strings.TrimSpace(q.Pattern) == "" {
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s ===", num, qType),
			body:   "Error: 'pattern' is required.",
			isErr:  true,
		}
	}

	target, err := resolveQueryTarget(baseCwd, q.Path)
	if err != nil {
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s: %q ===", num, qType, q.Pattern),
			body:   fmt.Sprintf("Error: %v", err),
			isErr:  true,
		}
	}

	maxRes := q.MaxResults
	if maxRes <= 0 {
		maxRes = DefaultMaxRes
	}
	if maxRes > MaxResultsLimit {
		maxRes = MaxResultsLimit
	}

	ctxLines := q.ContextLines
	if ctxLines < 0 {
		ctxLines = 0
	}
	if ctxLines > MaxContextLines {
		ctxLines = MaxContextLines
	}

	caseSensitive := true
	if q.CaseSensitive != nil {
		caseSensitive = *q.CaseSensitive
	}

	mode := strings.ToLower(strings.TrimSpace(q.OutputMode))
	if mode == "" {
		mode = "content"
	}
	if mode != "content" && mode != "files_with_matches" && mode != "count" {
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s: %q ===", num, qType, q.Pattern),
			body:   fmt.Sprintf("Error: invalid outputMode %q (use content | files_with_matches | count)", q.OutputMode),
			isErr:  true,
		}
	}

	var body string
	switch qType {
	case "text", "regex":
		body, err = runContentSearch(ctx, qType == "text", q, target, baseCwd, mode, caseSensitive, ctxLines, maxRes)
	case "glob":
		body, err = runGlobSearch(ctx, q, target, baseCwd, maxRes)
	case "fuzzy":
		body, err = runFuzzySearch(ctx, q, target, baseCwd, maxRes)
	case "git":
		body, err = runReadOnlyGit(ctx, q.Pattern, target)
	default:
		return queryOutput{
			header: fmt.Sprintf("=== [%d] %s ===", num, qType),
			body:   fmt.Sprintf("Error: unsupported query type %q (valid: text, regex, glob, fuzzy, git)", q.Type),
			isErr:  true,
		}
	}

	header := fmt.Sprintf("=== [%d] %s: %s ===", num, qType, q.Pattern)
	if q.Path != "" {
		header = fmt.Sprintf("=== [%d] %s (%s): %s ===", num, qType, q.Path, q.Pattern)
	}
	if err != nil {
		return queryOutput{header: header, body: "Error: " + err.Error(), isErr: true}
	}
	if strings.TrimSpace(body) == "" {
		return queryOutput{header: header, body: "(no matches)"}
	}
	return queryOutput{
		header:    header,
		body:      strings.TrimRight(body, "\n"),
		isGitDiff: qType == "git" && isGitDiffSubcommand(q.Pattern),
	}
}
