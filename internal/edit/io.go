package edit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
)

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

const verifyWaitDelay = 2 * time.Second

func clampVerifyTimeout(timeoutSec int) time.Duration {
	if timeoutSec <= 0 {
		return DefaultVerifyTimeout
	}
	maxSec := int(MaxVerifyTimeout / time.Second)
	if timeoutSec > maxSec {
		return MaxVerifyTimeout
	}
	return time.Duration(timeoutSec) * time.Second
}

func runVerify(ctx context.Context, spec *VerifySpec, baseCwd string, maxBytes int) (string, bool) {
	timeout := clampVerifyTimeout(spec.TimeoutSec)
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
	configureVerifyCmd(cmd)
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
