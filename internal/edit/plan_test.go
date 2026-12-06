package edit

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func countHintSnippetLines(hint string) int {
	n := 0
	for _, line := range strings.Split(hint, "\n") {
		if strings.HasPrefix(line, "    L") {
			n++
		}
	}
	return n
}

func TestBuildClosestLineHintAdaptiveWindow(t *testing.T) {
	var fileLines []string
	for i := 1; i <= 60; i++ {
		fileLines = append(fileLines, fmt.Sprintf("func handler%03d(ctx context.Context) error { return step%03d(ctx) }", i, i))
	}
	normText := strings.Join(fileLines, "\n") + "\n"
	lineStarts := computeLineStarts(normText)

	t.Run("short_1_line_hunk", func(t *testing.T) {
		target := "func handler030(ctx context.Context) error { return step030Drifted(ctx) }"
		hint := buildClosestLineHint(normText, lineStarts, target, 0, 0)
		if !strings.Contains(hint, "closest match near L30:") {
			t.Fatalf("expected match near L30, got:\n%s", hint)
		}
		if got := countHintSnippetLines(hint); got != 6 {
			t.Fatalf("short 1-line hunk should emit 6 lines, got %d:\n%s", got, hint)
		}
		if !strings.Contains(hint, "    L30: ") {
			t.Fatalf("hint must contain best line L30:\n%s", hint)
		}
	})

	t.Run("medium_8_line_hunk_anchor_top", func(t *testing.T) {
		targetLines := []string{
			"func handler025(ctx context.Context) error { return step025(ctx) } // unique_long_top_anchor_token",
			"drifted line 2",
			"drifted line 3",
			"drifted line 4",
			"drifted line 5",
			"drifted line 6",
			"drifted line 7",
			"drifted line 8",
		}
		hint := buildClosestLineHint(normText, lineStarts, strings.Join(targetLines, "\n"), 0, 0)
		if !strings.Contains(hint, "closest match near L25:") {
			t.Fatalf("expected match near L25, got:\n%s", hint)
		}
		if got := countHintSnippetLines(hint); got != 12 {
			t.Fatalf("medium 8-line hunk should emit 12 lines, got %d:\n%s", got, hint)
		}
		// Should cover the entire 8-line span L25..L32 plus context around it.
		for _, wantLine := range []string{"    L23: ", "    L25: ", "    L32: ", "    L34: "} {
			if !strings.Contains(hint, wantLine) {
				t.Fatalf("expected %q in medium top-anchored hint:\n%s", wantLine, hint)
			}
		}
	})

	t.Run("medium_8_line_hunk_anchor_bottom", func(t *testing.T) {
		targetLines := []string{
			"drifted line 1",
			"drifted line 2",
			"drifted line 3",
			"drifted line 4",
			"drifted line 5",
			"drifted line 6",
			"drifted line 7",
			"func handler032(ctx context.Context) error { return step032(ctx) } // unique_long_bottom_anchor_token",
		}
		hint := buildClosestLineHint(normText, lineStarts, strings.Join(targetLines, "\n"), 0, 0)
		if !strings.Contains(hint, "closest match near L32:") {
			t.Fatalf("expected match near L32, got:\n%s", hint)
		}
		if got := countHintSnippetLines(hint); got != 12 {
			t.Fatalf("medium 8-line hunk should emit 12 lines, got %d:\n%s", got, hint)
		}
		for _, wantLine := range []string{"    L23: ", "    L25: ", "    L32: ", "    L34: "} {
			if !strings.Contains(hint, wantLine) {
				t.Fatalf("expected %q in medium bottom-anchored hint:\n%s", wantLine, hint)
			}
		}
	})

	t.Run("tall_25_line_hunk", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			anchorPos int
			wantLine  string
		}{
			{name: "middle", anchorPos: 12, wantLine: "    L35: "},
			{name: "top", anchorPos: 0, wantLine: "    L35: "},
			{name: "bottom", anchorPos: 24, wantLine: "    L35: "},
		} {
			var targetLines []string
			for i := 0; i < 25; i++ {
				if i == tc.anchorPos {
					targetLines = append(targetLines, "func handler035(ctx context.Context) error { return step035(ctx) } // tall_anchor_"+tc.name)
				} else {
					targetLines = append(targetLines, fmt.Sprintf("short_%d", i))
				}
			}
			hint := buildClosestLineHint(normText, lineStarts, strings.Join(targetLines, "\n"), 0, 0)
			if !strings.Contains(hint, "closest match near L35:") {
				t.Fatalf("[%s] expected match near L35, got:\n%s", tc.name, hint)
			}
			if got := countHintSnippetLines(hint); got != 16 {
				t.Fatalf("[%s] tall 25-line hunk should cap at 16 lines, got %d:\n%s", tc.name, got, hint)
			}
			if !strings.Contains(hint, tc.wantLine) {
				t.Fatalf("[%s] hint must contain best line %q:\n%s", tc.name, tc.wantLine, hint)
			}
		}
	})

	t.Run("file_boundaries_clamped_without_phantom_trailing_line", func(t *testing.T) {
		topHint := buildClosestLineHint(normText, lineStarts, "func handler001(ctx context.Context) error { return step001Drift(ctx) }", 0, 0)
		if got := countHintSnippetLines(topHint); got != 6 {
			t.Fatalf("top-boundary hint should still emit 6 lines, got %d:\n%s", got, topHint)
		}
		if !strings.Contains(topHint, "    L1: ") || !strings.Contains(topHint, "    L6: ") {
			t.Fatalf("expected L1..L6 at top boundary:\n%s", topHint)
		}

		botHint := buildClosestLineHint(normText, lineStarts, "func handler060(ctx context.Context) error { return step060Drift(ctx) }", 0, 0)
		if got := countHintSnippetLines(botHint); got != 6 {
			t.Fatalf("bottom-boundary hint should emit 6 lines, got %d:\n%s", got, botHint)
		}
		if strings.Contains(botHint, "    L61:") {
			t.Fatalf("bottom-boundary hint emitted phantom L61 line:\n%s", botHint)
		}
		if !strings.Contains(botHint, "    L55: ") || !strings.Contains(botHint, "    L60: ") {
			t.Fatalf("expected L55..L60 at bottom boundary:\n%s", botHint)
		}
	})
}

func TestBuildClosestLineHintByteCapAndLineClip(t *testing.T) {
	var fileLines []string
	for i := 1; i <= 30; i++ {
		// 180+ bytes per line including multibyte UTF-8 characters.
		fileLines = append(fileLines, fmt.Sprintf("const item%03dIdentifier = %q // %s", i, strings.Repeat("x", 100), strings.Repeat("λ", 40)))
	}
	normText := strings.Join(fileLines, "\n") + "\n"
	lineStarts := computeLineStarts(normText)

	var targetLines []string
	for i := 0; i < 16; i++ {
		targetLines = append(targetLines, fmt.Sprintf("pad_%d", i))
	}
	targetLines[15] = `const item020Identifier = "drifted_value_for_bottom_anchor_matching"`

	hint := buildClosestLineHint(normText, lineStarts, strings.Join(targetLines, "\n"), 0, 0)
	if hint == "" {
		t.Fatal("expected non-empty hint")
	}
	if !utf8.ValidString(hint) {
		t.Fatalf("hint is not valid UTF-8")
	}
	if len(hint) > closestHintMaxBytes {
		t.Fatalf("hint exceeded %d byte cap: got %d bytes", closestHintMaxBytes, len(hint))
	}
	if !strings.Contains(hint, "    L20: ") {
		t.Fatalf("byte-capped hint must preserve bestLine L20:\n%s", hint)
	}
	for _, line := range strings.Split(hint, "\n") {
		if !strings.HasPrefix(line, "    L") {
			continue
		}
		idx := strings.Index(line, ": ")
		if idx < 0 {
			continue
		}
		body := line[idx+2:]
		if len(body) > closestHintMaxLineB {
			t.Fatalf("snippet line exceeded %d bytes (%d): %q", closestHintMaxLineB, len(body), body)
		}
		if !strings.HasSuffix(body, "...") {
			t.Fatalf("expected long snippet line to be clipped with ellipsis: %q", body)
		}
	}
}
