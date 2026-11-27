package edit

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
