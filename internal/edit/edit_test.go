package edit

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Dankosik/agent-fast/internal/budget"
)

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAtomicMultiFileEditAndVerify(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	bPath := filepath.Join(dir, "b.txt")

	if err := os.WriteFile(aPath, []byte("line1\r\noldA\r\nline3\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("\xEF\xBB\xBFhello world\nsecond\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{
				"path": "a.txt",
				"hunks": []map[string]any{
					{"target": "oldA\nline3", "replacement": "newA\nline3_updated"},
				},
			},
			{
				"path": "b.txt",
				"hunks": []map[string]any{
					{"target": "hello world", "replacement": "hello go"},
				},
			},
			{
				"path":   "nested/c.txt",
				"create": "created file\n",
			},
		}),
		VerifyRaw: mustRaw(t, "test -f nested/c.txt && echo ok"),
	}, "")

	if res.IsError {
		t.Fatalf("unexpected error:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "Verify [PASS]") {
		t.Fatalf("expected verify PASS:\n%s", res.Text)
	}

	// Verify CRLF preserved in a.txt
	gotA, _ := os.ReadFile(aPath)
	if string(gotA) != "line1\r\nnewA\r\nline3_updated\r\n" {
		t.Fatalf("CRLF not preserved in a.txt: %q", string(gotA))
	}

	// Verify UTF-8 BOM & permissions preserved in b.txt
	gotB, _ := os.ReadFile(bPath)
	if !bytes.HasPrefix(gotB, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("UTF-8 BOM lost in b.txt")
	}
	if string(gotB[3:]) != "hello go\nsecond\n" {
		t.Fatalf("unexpected b.txt: %q", string(gotB[3:]))
	}
	stB, _ := os.Stat(bPath)
	if stB.Mode().Perm() != 0o600 {
		t.Fatalf("mode not preserved: got %o want 600", stB.Mode().Perm())
	}
}

func TestAtomicAbortLeavesDiskUntouched(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	bPath := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(aPath, []byte("alpha\n"), 0o644)
	_ = os.WriteFile(bPath, []byte("beta_actual_line\n"), 0o644)

	res := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "a.txt", "hunks": []map[string]any{{"target": "alpha", "replacement": "ALPHA"}}},
			{"path": "b.txt", "hunks": []map[string]any{{"target": "beta_missing_line", "replacement": "BETA"}}},
		}),
	}, "")

	if !res.IsError {
		t.Fatalf("expected error on missing target")
	}
	if !strings.Contains(res.Text, "closest match near L1") {
		t.Fatalf("expected closest match hint:\n%s", res.Text)
	}
	gotA, _ := os.ReadFile(aPath)
	if string(gotA) != "alpha\n" {
		t.Fatalf("a.txt should remain untouched on atomic abort, got %q", string(gotA))
	}
}

func TestBestEffortPartialCommitAndSymlink(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real.txt")
	linkPath := filepath.Join(dir, "link.txt")
	_ = os.WriteFile(realPath, []byte("v1\n"), 0o644)
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Skip("symlinks unsupported")
	}

	res := Run(context.Background(), Input{
		Cwd:        dir,
		BestEffort: true,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "link.txt", "hunks": []map[string]any{{"target": "v1", "replacement": "v2"}}},
			{"path": "missing.txt", "hunks": []map[string]any{{"target": "x", "replacement": "y"}}},
		}),
	}, "")

	if !res.IsError {
		t.Fatalf("expected isError=true when one file fails in bestEffort")
	}
	// Symlink must still be a symlink and target updated.
	lst, err := os.Lstat(linkPath)
	if err != nil || lst.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was destroyed!")
	}
	got, _ := os.ReadFile(realPath)
	if string(got) != "v2\n" {
		t.Fatalf("symlink target not updated: %q", string(got))
	}
}

func TestRejectsNonUTF8AndBinary(t *testing.T) {
	dir := t.TempDir()
	badUTF8 := filepath.Join(dir, "latin1.txt")
	binFile := filepath.Join(dir, "bin.dat")
	_ = os.WriteFile(badUTF8, []byte{0xFF, 0xFE, 0x00, 0x41}, 0o644)
	_ = os.WriteFile(binFile, []byte{0x89, 0x50, 0x4E, 0x47, 0x00, 0x01}, 0o644)

	res := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "latin1.txt", "hunks": []map[string]any{{"target": "A", "replacement": "B"}}},
		}),
	}, "")
	if !res.IsError {
		t.Fatalf("expected rejection of UTF-16 file")
	}

	res2 := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "bin.dat", "create": "text", "overwrite": true},
		}),
	}, "")
	if !res2.IsError {
		t.Fatalf("expected rejection of overwriting binary file")
	}
}

func TestVerifyUsesEnrichedPATH(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "path.txt")

	res := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "note.txt", "create": "hello\n"},
		}),
		VerifyRaw: mustRaw(t, `printf '%s' "$PATH" > path.txt`),
	}, "")

	if res.IsError {
		t.Fatalf("unexpected error:\n%s", res.Text)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != budget.EnrichedPATH() {
		t.Fatalf("verify PATH mismatch:\ngot:  %q\nwant: %q", string(got), budget.EnrichedPATH())
	}
}

func TestVerifyTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")

	start := time.Now()
	res := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "trigger.txt", "create": "ok\n"},
		}),
		VerifyRaw:        mustRaw(t, `sleep 30 & echo "$!" > child.pid; echo started; wait`),
		VerifyTimeoutSec: 1,
	}, "")
	elapsed := time.Since(start)

	if !res.IsError {
		t.Fatalf("expected timeout error, got success:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "Verify [TIMEOUT]") {
		t.Fatalf("expected Verify [TIMEOUT] in output:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "started") {
		t.Fatalf("expected child startup output to be captured:\n%s", res.Text)
	}
	if elapsed >= 4*time.Second {
		t.Fatalf("verify timeout hung on background child holding stdout open: took %s (want < 4s)", elapsed)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected background child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid background child pid %q: %v", string(rawPID), err)
	}
	assertPIDTerminated(t, pid)
}

func TestDefaultMaxVerifyAndLegacyMaxVerifyChars(t *testing.T) {
	if DefaultMaxVerify != 6500 {
		t.Fatalf("DefaultMaxVerify = %d, want 6500", DefaultMaxVerify)
	}
	for _, tc := range []struct{ in, want int }{
		{-50, 6500}, {0, 6500}, {1, 300}, {299, 300},
		{300, 300}, {4200, 4200}, {7500, 7500}, {99999, 7500},
	} {
		if got := clampMaxVerifyChars(tc.in); got != tc.want {
			t.Errorf("clampMaxVerifyChars(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}

	dir := t.TempDir()
	// Emit ~12KB of failing verify output to test default 6500 B budget vs legacy maxVerifyChars override.
	noisyCmd := `i=0; while [ "$i" -lt 240 ]; do printf 'ERR_LINE_%03d: 0123456789abcdef0123456789abcdef\n' "$i"; i=$((i+1)); done; exit 1`

	resDefault := Run(context.Background(), Input{
		Cwd: dir,
		EditsRaw: mustRaw(t, []map[string]any{
			{"path": "f1.txt", "create": "hello\n"},
		}),
		VerifyRaw: mustRaw(t, noisyCmd),
	}, "")
	if !resDefault.IsError {
		t.Fatalf("expected failing verify")
	}
	if len(resDefault.Text) <= 4500 {
		t.Fatalf("expected raised DefaultMaxVerify (6500) to preserve >4500 bytes, got %d bytes", len(resDefault.Text))
	}
	if len(resDefault.Text) > budget.DefaultInlineMaxBytes {
		t.Fatalf("response exceeded inline cap: %d > %d", len(resDefault.Text), budget.DefaultInlineMaxBytes)
	}

	// Legacy maxVerifyChars JSON field must still parse and bound verify output cleanly.
	payload := mustRaw(t, map[string]any{
		"cwd":            dir,
		"edits":          []map[string]any{{"path": "f2.txt", "create": "world\n"}},
		"verify":         noisyCmd,
		"maxVerifyChars": 400,
	})
	var legacyIn Input
	if err := json.Unmarshal(payload, &legacyIn); err != nil {
		t.Fatalf("failed to unmarshal legacy maxVerifyChars: %v", err)
	}
	if legacyIn.MaxVerifyChars != 400 {
		t.Fatalf("legacy maxVerifyChars = %d, want 400", legacyIn.MaxVerifyChars)
	}
	resLegacy := Run(context.Background(), legacyIn, "")
	if !resLegacy.IsError {
		t.Fatalf("expected failing verify on legacy maxVerifyChars")
	}
	if len(resLegacy.Text) >= 1000 {
		t.Fatalf("legacy maxVerifyChars=400 was not respected: got %d bytes", len(resLegacy.Text))
	}
}

func TestAtomicAbortBestEffortHint(t *testing.T) {
	setupFiles := func(t *testing.T, n int) string {
		t.Helper()
		dir := t.TempDir()
		for i := 1; i <= n; i++ {
			name := filepath.Join(dir, "f"+strconv.Itoa(i)+".txt")
			if err := os.WriteFile(name, []byte("ok_line\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	t.Run("1_file_atomic_abort_omits_hint", func(t *testing.T) {
		dir := setupFiles(t, 1)
		res := Run(context.Background(), Input{
			Cwd: dir,
			EditsRaw: mustRaw(t, []map[string]any{
				{"path": "f1.txt", "hunks": []map[string]any{{"target": "missing", "replacement": "x"}}},
			}),
		}, "")
		if !res.IsError {
			t.Fatalf("expected error")
		}
		if strings.Contains(res.Text, bestEffortBatchHint) {
			t.Fatalf("1-file atomic abort must NOT include bestEffort hint:\n%s", res.Text)
		}
	})

	t.Run("2_file_atomic_abort_omits_hint", func(t *testing.T) {
		dir := setupFiles(t, 2)
		res := Run(context.Background(), Input{
			Cwd: dir,
			EditsRaw: mustRaw(t, []map[string]any{
				{"path": "f1.txt", "hunks": []map[string]any{{"target": "ok_line", "replacement": "updated"}}},
				{"path": "f2.txt", "hunks": []map[string]any{{"target": "missing", "replacement": "x"}}},
			}),
		}, "")
		if !res.IsError {
			t.Fatalf("expected error")
		}
		if strings.Contains(res.Text, bestEffortBatchHint) {
			t.Fatalf("2-file atomic abort must NOT include bestEffort hint:\n%s", res.Text)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "f1.txt"))
		if string(got) != "ok_line\n" {
			t.Fatalf("f1.txt should remain untouched on atomic abort, got %q", string(got))
		}
	})

	t.Run("3_file_atomic_abort_includes_hint_and_preserves_atomicity", func(t *testing.T) {
		dir := setupFiles(t, 3)
		res := Run(context.Background(), Input{
			Cwd: dir,
			EditsRaw: mustRaw(t, []map[string]any{
				{"path": "f1.txt", "hunks": []map[string]any{{"target": "ok_line", "replacement": "updated1"}}},
				{"path": "f2.txt", "hunks": []map[string]any{{"target": "ok_line", "replacement": "updated2"}}},
				{"path": "f3.txt", "hunks": []map[string]any{{"target": "missing", "replacement": "x"}}},
			}),
		}, "")
		if !res.IsError {
			t.Fatalf("expected error")
		}
		if !strings.Contains(res.Text, bestEffortBatchHint) {
			t.Fatalf("3-file atomic abort must include bestEffort hint:\n%s", res.Text)
		}
		for _, name := range []string{"f1.txt", "f2.txt"} {
			got, _ := os.ReadFile(filepath.Join(dir, name))
			if string(got) != "ok_line\n" {
				t.Fatalf("%s should remain untouched on atomic abort, got %q", name, string(got))
			}
		}
	})

	t.Run("3_file_bestEffort_omits_hint", func(t *testing.T) {
		dir := setupFiles(t, 3)
		res := Run(context.Background(), Input{
			Cwd:        dir,
			BestEffort: true,
			EditsRaw: mustRaw(t, []map[string]any{
				{"path": "f1.txt", "hunks": []map[string]any{{"target": "ok_line", "replacement": "updated1"}}},
				{"path": "f2.txt", "hunks": []map[string]any{{"target": "ok_line", "replacement": "updated2"}}},
				{"path": "f3.txt", "hunks": []map[string]any{{"target": "missing", "replacement": "x"}}},
			}),
		}, "")
		if !res.IsError {
			t.Fatalf("expected error because f3 failed")
		}
		if strings.Contains(res.Text, bestEffortBatchHint) {
			t.Fatalf("bestEffort: true must NOT include bestEffort hint:\n%s", res.Text)
		}
		got, _ := os.ReadFile(filepath.Join(dir, "f1.txt"))
		if string(got) != "updated1\n" {
			t.Fatalf("expected f1.txt to be committed in bestEffort mode, got %q", string(got))
		}
	})
}

func TestVerifyTimeoutClamping(t *testing.T) {
	for _, tc := range []struct {
		sec  int
		want time.Duration
	}{
		{-100, DefaultVerifyTimeout}, {-1, DefaultVerifyTimeout}, {0, DefaultVerifyTimeout},
		{1, 1 * time.Second}, {30, 30 * time.Second}, {120, 120 * time.Second},
		{121, MaxVerifyTimeout}, {99999, MaxVerifyTimeout}, {math.MaxInt, MaxVerifyTimeout},
	} {
		got := clampVerifyTimeout(tc.sec)
		if got != tc.want {
			t.Errorf("clampVerifyTimeout(%d) = %s, want %s", tc.sec, got, tc.want)
		}
		if got < time.Second || got > MaxVerifyTimeout {
			t.Errorf("clampVerifyTimeout(%d) = %s outside [1s, %s]", tc.sec, got, MaxVerifyTimeout)
		}
	}

	// Verify end-to-end Run handles out-of-range verifyTimeoutSec and verify.timeoutSec cleanly.
	for _, tc := range []struct {
		verify     any
		timeoutSec int
	}{
		{verify: "echo ok", timeoutSec: -5},
		{verify: "echo ok", timeoutSec: 0},
		{verify: "echo ok", timeoutSec: 999999999},
		{verify: map[string]any{"command": "echo ok", "timeoutSec": 999999999}, timeoutSec: 0},
		{verify: map[string]any{"command": "echo ok", "timeoutSec": -10}, timeoutSec: -5},
	} {
		dir := t.TempDir()
		res := Run(context.Background(), Input{
			Cwd: dir,
			EditsRaw: mustRaw(t, []map[string]any{
				{"path": "ok.txt", "create": "hi\n"},
			}),
			VerifyRaw:        mustRaw(t, tc.verify),
			VerifyTimeoutSec: tc.timeoutSec,
		}, "")
		if res.IsError || !strings.Contains(res.Text, "Verify [PASS]") {
			t.Fatalf("verify=%v timeoutSec=%d should clamp safely and pass, got isError=%v:\n%s", tc.verify, tc.timeoutSec, res.IsError, res.Text)
		}
	}
}
