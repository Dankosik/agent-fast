package edit

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Dankosik/agent-fast/internal/budget"
)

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

const (
	closestHintMinLines = 6
	closestHintMaxLines = 16
	closestHintMaxLineB = 120
	closestHintMaxBytes = 1400
)

func buildClosestLineHint(normText string, lineStarts []int, target string, startLine, endLine int) string {
	lines := strings.Split(normText, "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	rawTargetLines := strings.Split(target, "\n")
	targetLineCount := len(rawTargetLines)
	anchor := ""
	anchorIdx := 0
	for idx, tl := range rawTargetLines {
		if trimmed := strings.TrimSpace(tl); len(trimmed) > len(anchor) {
			anchor = trimmed
			anchorIdx = idx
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

	win := max(closestHintMinLines, min(targetLineCount+4, closestHintMaxLines))
	lo, hi := computeHintWindow(len(lines), bestLine, win, targetLineCount, anchorIdx)

	header := fmt.Sprintf("  closest match near L%d:", bestLine+1)
	entries := make([]string, hi-lo+1)
	totalLen := len(header)
	for i := lo; i <= hi; i++ {
		snippet := lines[i]
		if len(snippet) > closestHintMaxLineB {
			snippet = budget.SliceUTF8Bytes(snippet, closestHintMaxLineB-3) + "..."
		}
		entry := fmt.Sprintf("\n    L%d: %s", i+1, snippet)
		entries[i-lo] = entry
		totalLen += len(entry)
	}

	// Keep the hint within closestHintMaxBytes by trimming the lines farthest from bestLine.
	startIdx := 0
	endIdx := len(entries) - 1
	bestOffset := bestLine - lo
	for totalLen > closestHintMaxBytes && startIdx < endIdx {
		distLo := bestOffset - startIdx
		distHi := endIdx - bestOffset
		if distLo >= distHi && startIdx < bestOffset {
			totalLen -= len(entries[startIdx])
			startIdx++
		} else if endIdx > bestOffset {
			totalLen -= len(entries[endIdx])
			endIdx--
		} else {
			totalLen -= len(entries[startIdx])
			startIdx++
		}
	}

	var b strings.Builder
	b.Grow(totalLen)
	b.WriteString(header)
	for i := startIdx; i <= endIdx; i++ {
		b.WriteString(entries[i])
	}
	return budget.TruncateUTF8(b.String(), closestHintMaxBytes)
}

func computeHintWindow(numLines, bestLine, win, targetLineCount, anchorIdx int) (int, int) {
	span := win - 1
	var before, after int
	if targetLineCount <= win {
		pad := win - targetLineCount
		before = anchorIdx + pad/2
		after = span - before
	} else {
		halfBefore := span / 2
		halfAfter := span - halfBefore
		tailLines := targetLineCount - 1 - anchorIdx
		switch {
		case anchorIdx < halfBefore:
			before = min(halfBefore, anchorIdx+2)
			after = span - before
		case tailLines < halfAfter:
			after = min(halfAfter, tailLines+2)
			before = span - after
		default:
			before = halfBefore
			after = halfAfter
		}
	}

	lo := bestLine - before
	hi := bestLine + after
	if lo < 0 {
		hi = min(numLines-1, hi+(-lo))
		lo = 0
	}
	if hi >= numLines {
		lo = max(0, lo-(hi-(numLines-1)))
		hi = numLines - 1
	}
	return lo, hi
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
