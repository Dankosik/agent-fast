package budget

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultInlineMaxBytes keeps MCP tool responses well below Antigravity's
	// ~10 KB UTF-8 disk-spill threshold (with headroom for JSON-RPC wrappers).
	DefaultInlineMaxBytes = 8800

	// DefaultSnapshotMaxBytes caps SessionStart workspace snapshots so they stay
	// tiny in the cached prompt prefix.
	DefaultSnapshotMaxBytes = 1500
)

var (
	ansiRe              = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	lineEraseCSIRe      = regexp.MustCompile(`\x1b\[(?:2K|0?K)`)
	leadingClearToEOLRe = regexp.MustCompile(`^(?:\x1b\[0?K)+`)
)

// StripANSI removes standard ANSI CSI/OSC escape sequences.
func StripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

// NormalizeTerminalOutput strips ANSI escapes and collapses carriage-return
// spinner/progress overwrites so transient frames never leak into tool output.
func NormalizeTerminalOutput(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))

	for _, line := range lines {
		if line == "" {
			out = append(out, "")
			continue
		}
		hadErase := lineEraseCSIRe.MatchString(line)
		working := line
		if idx := strings.LastIndex(working, "\x1b[2K"); idx != -1 {
			working = working[idx+4:]
		}
		if !strings.ContainsRune(working, '\r') && !hadErase {
			out = append(out, StripANSI(working))
			continue
		}

		frames := strings.Split(working, "\r")
		cur := ""
		for idx, seg := range frames {
			if idx > 0 && leadingClearToEOLRe.MatchString(seg) {
				seg = leadingClearToEOLRe.ReplaceAllString(seg, "")
				cur = StripANSI(seg)
				continue
			}
			clean := StripANSI(seg)
			if clean != "" {
				cur = clean
			}
		}
		if hadErase && cur == "" {
			continue
		}
		out = append(out, cur)
	}

	return strings.TrimRight(strings.Join(out, "\n"), " \t\n")
}

// SliceUTF8Bytes returns the longest prefix of s whose UTF-8 byte length is <= maxBytes.
func SliceUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// SliceUTF8BytesTail returns the longest suffix of s whose UTF-8 byte length is <= maxBytes.
func SliceUTF8BytesTail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// TruncateUTF8 trims s to fit within maxBytes UTF-8 bytes, appending a notice
// when truncated. Always guarantees len(result) <= maxBytes (when maxBytes > 0).
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}

	notice := fmt.Sprintf("\n... [truncated: %d total bytes]", len(s))
	if maxBytes <= len(notice)+16 {
		return SliceUTF8Bytes(s, maxBytes)
	}

	bodyBudget := maxBytes - len(notice)
	prefix := SliceUTF8Bytes(s, bodyBudget)
	if nl := strings.LastIndexByte(prefix, '\n'); nl > 0 && nl > bodyBudget/2 {
		prefix = prefix[:nl]
	}
	return prefix + notice
}

// TruncateHeadTailUTF8 preserves ~38% from the start and ~62% from the end so
// both initial root-cause errors and final test/build summaries survive.
func TruncateHeadTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	total := len(s)
	if total <= maxBytes {
		return s
	}
	if maxBytes < 140 {
		return TruncateUTF8(s, maxBytes)
	}

	maxMarker := fmt.Sprintf("\n... [truncated: folded %d middle bytes; total %d bytes] ...\n", total, total)
	contentBudget := maxBytes - len(maxMarker)
	if contentBudget < 48 {
		return TruncateUTF8(s, maxBytes)
	}

	headBudget := max(16, (contentBudget*38)/100)
	tailBudget := max(24, contentBudget-headBudget)

	head := SliceUTF8Bytes(s, headBudget)
	if nl := strings.LastIndexByte(head, '\n'); nl > 0 && nl > headBudget/2 {
		head = head[:nl]
	}

	tail := SliceUTF8BytesTail(s, tailBudget)
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && len(tail)-nl-1 > tailBudget/2 {
		tail = tail[nl+1:]
	}

	folded := max(0, total-len(head)-len(tail))
	marker := fmt.Sprintf("\n... [truncated: folded %d middle bytes; total %d bytes] ...\n", folded, total)
	res := head + marker + tail
	if len(res) > maxBytes {
		return TruncateUTF8(s, maxBytes)
	}
	return res
}

// WaterFillBudgets fairly distributes totalBudget bytes across sections so
// smaller sections keep their full content while large sections share the rest.
func WaterFillBudgets(sizes []int, totalBudget int) []int {
	n := len(sizes)
	if n == 0 || totalBudget <= 0 {
		return make([]int, n)
	}

	type item struct {
		idx  int
		size int
	}
	order := make([]item, n)
	totalNeeded := 0
	for i, sz := range sizes {
		if sz < 0 {
			sz = 0
		}
		order[i] = item{idx: i, size: sz}
		totalNeeded += sz
	}

	alloc := make([]int, n)
	if totalNeeded <= totalBudget {
		for i, it := range order {
			alloc[i] = it.size
		}
		return alloc
	}

	sort.Slice(order, func(i, j int) bool {
		if order[i].size != order[j].size {
			return order[i].size < order[j].size
		}
		return order[i].idx < order[j].idx
	})

	remaining := totalBudget
	for i, it := range order {
		left := n - i
		share := remaining / left
		if it.size <= share {
			alloc[it.idx] = it.size
			remaining -= it.size
		} else {
			rem := remaining % left
			for j := i; j < n; j++ {
				extra := 0
				if j-i < rem {
					extra = 1
				}
				alloc[order[j].idx] = share + extra
			}
			break
		}
	}
	return alloc
}

// FitSections joins sections with sep while guaranteeing len(out) <= maxBytes.
func FitSections(sections []string, sep string, maxBytes int, headTail bool) string {
	if len(sections) == 0 || maxBytes <= 0 {
		return ""
	}
	sepBytes := len(sep) * (len(sections) - 1)
	avail := maxBytes - sepBytes
	if avail <= 0 {
		return TruncateUTF8(strings.Join(sections, sep), maxBytes)
	}

	sizes := make([]int, len(sections))
	for i, s := range sections {
		sizes[i] = len(s)
	}
	budgets := WaterFillBudgets(sizes, avail)
	fitted := make([]string, len(sections))
	for i, s := range sections {
		if len(s) <= budgets[i] {
			fitted[i] = s
		} else if headTail {
			fitted[i] = TruncateHeadTailUTF8(s, budgets[i])
		} else {
			fitted[i] = TruncateUTF8(s, budgets[i])
		}
	}
	joined := strings.Join(fitted, sep)
	if len(joined) > maxBytes {
		return TruncateUTF8(joined, maxBytes)
	}
	return joined
}
