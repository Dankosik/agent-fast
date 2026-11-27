package budget

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSliceUTF8BytesMultibyte(t *testing.T) {
	s := "Привет мир 🚀 тест"
	for limit := 0; limit <= len(s)+5; limit++ {
		prefix := SliceUTF8Bytes(s, limit)
		if !utf8.ValidString(prefix) {
			t.Fatalf("invalid UTF-8 prefix at limit %d: %q", limit, prefix)
		}
		if len(prefix) > limit {
			t.Fatalf("prefix exceeded limit %d: got %d", limit, len(prefix))
		}

		suffix := SliceUTF8BytesTail(s, limit)
		if !utf8.ValidString(suffix) {
			t.Fatalf("invalid UTF-8 suffix at limit %d: %q", limit, suffix)
		}
		if len(suffix) > limit {
			t.Fatalf("suffix exceeded limit %d: got %d", limit, len(suffix))
		}
	}
}

func TestTruncateHeadTailUTF8(t *testing.T) {
	var b strings.Builder
	b.WriteString("FIRST ERROR: undefined foo\n")
	for i := 0; i < 200; i++ {
		b.WriteString("noise line middle content 0123456789\n")
	}
	b.WriteString("FINAL SUMMARY: 1 failed, 42 passed\n")

	out := TruncateHeadTailUTF8(b.String(), 400)
	if len(out) > 400 {
		t.Fatalf("expected <= 400 bytes, got %d", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatalf("output is not valid UTF-8")
	}
	if !strings.Contains(out, "FIRST ERROR") {
		t.Fatalf("missing head error in output: %q", out)
	}
	if !strings.Contains(out, "FINAL SUMMARY") {
		t.Fatalf("missing tail summary in output: %q", out)
	}
}

func TestNormalizeTerminalOutput(t *testing.T) {
	raw := "\x1b[32mPASS\x1b[0m\r\nloading 10%\rloading 50%\r\x1b[Kdone!\n\x1b[2K\nnext"
	got := NormalizeTerminalOutput(raw)
	want := "PASS\ndone!\nnext"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWaterFillBudgets(t *testing.T) {
	got := WaterFillBudgets([]int{50, 500, 1000}, 450)
	if got[0] != 50 || got[1] != 200 || got[2] != 200 {
		t.Fatalf("unexpected waterfill: %v", got)
	}
}

func TestFitSectionsRespectsCap(t *testing.T) {
	sections := []string{
		"short",
		strings.Repeat("строка-кириллицы\n", 100),
		strings.Repeat("another-long-line\n", 100),
	}
	out := FitSections(sections, "\n\n", 600, false)
	if len(out) > 600 {
		t.Fatalf("FitSections exceeded 600 bytes: %d", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatalf("invalid UTF-8")
	}
	if !strings.HasPrefix(out, "short\n\n") {
		t.Fatalf("small section should remain untouched: %q", out[:min(40, len(out))])
	}
}
