package budget

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func resetEnrichedPathCache() {
	enrichedPathOnce = sync.Once{}
	enrichedPathVal = ""
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestBuildEnrichedPATHPrecedenceAndDedup(t *testing.T) {
	tmp := t.TempDir()
	first := filepath.Join(tmp, "first")
	second := filepath.Join(tmp, "second")
	candA := filepath.Join(tmp, "candA")
	candB := filepath.Join(tmp, "candB")
	missingDir := filepath.Join(tmp, "does-not-exist")
	notADir := filepath.Join(tmp, "a-file")

	for _, d := range []string{first, second, candA, candB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// second has a trailing slash; candA is already present via duplicate candidate check.
	current := strings.Join([]string{first, second + string(os.PathSeparator)}, string(os.PathListSeparator))
	got := buildEnrichedPATH(current, []string{second, missingDir, notADir, candA, candA, candB})
	parts := filepath.SplitList(got)

	want := []string{first, second + string(os.PathSeparator), candA, candB}
	if !slices.Equal(parts, want) {
		t.Fatalf("buildEnrichedPATH:\ngot:  %v\nwant: %v", parts, want)
	}
}

func TestEnrichedPATHAndLookPathEnrichedWithStrippedPATH(t *testing.T) {
	resetEnrichedPathCache()
	t.Cleanup(resetEnrichedPathCache)

	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "sysbin")
	fakeHome := filepath.Join(tmp, "home")
	localBin := filepath.Join(fakeHome, ".local", "bin")
	cargoBin := filepath.Join(fakeHome, ".cargo", "bin")
	miseShims := filepath.Join(fakeHome, ".local", "share", "mise", "shims")

	for _, d := range []string{baseDir, localBin, cargoBin, miseShims} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeExecutable(t, filepath.Join(localBin, "fake-rg"))
	writeExecutable(t, filepath.Join(cargoBin, "fake-cargo"))
	writeExecutable(t, filepath.Join(miseShims, "fake-mise"))
	writeExecutable(t, filepath.Join(baseDir, "shadowed"))
	writeExecutable(t, filepath.Join(localBin, "shadowed"))

	// Non-executable file and directory must not match.
	if err := os.WriteFile(filepath.Join(localBin, "nonexec"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localBin, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink to executable should match.
	realTarget := filepath.Join(tmp, "real-tool")
	writeExecutable(t, realTarget)
	if err := os.Symlink(realTarget, filepath.Join(localBin, "linked-tool")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", baseDir)

	enriched := EnrichedPATH()
	parts := filepath.SplitList(enriched)
	if len(parts) < 4 || parts[0] != baseDir {
		t.Fatalf("expected stripped PATH entry %q first in %v", baseDir, parts)
	}
	for _, wantDir := range []string{localBin, cargoBin, miseShims} {
		if !slices.Contains(parts, wantDir) {
			t.Errorf("expected %q in EnrichedPATH %v", wantDir, parts)
		}
	}

	// Verify LookPathEnriched finds tools across standard dirs and preserves precedence.
	checks := map[string]string{
		"fake-rg":     filepath.Join(localBin, "fake-rg"),
		"fake-cargo":  filepath.Join(cargoBin, "fake-cargo"),
		"fake-mise":   filepath.Join(miseShims, "fake-mise"),
		"linked-tool": filepath.Join(localBin, "linked-tool"),
		"shadowed":    filepath.Join(baseDir, "shadowed"),
	}
	for bin, wantPath := range checks {
		gotPath, err := LookPathEnriched(bin)
		if err != nil {
			t.Errorf("LookPathEnriched(%q) unexpected error: %v", bin, err)
			continue
		}
		if gotPath != wantPath {
			t.Errorf("LookPathEnriched(%q) = %q, want %q", bin, gotPath, wantPath)
		}
	}

	// Explicit path with separator delegates directly.
	explicitPath := filepath.Join(localBin, "fake-rg")
	if gotPath, err := LookPathEnriched(explicitPath); err != nil || gotPath != explicitPath {
		t.Errorf("LookPathEnriched(%q) = (%q, %v), want (%q, nil)", explicitPath, gotPath, err, explicitPath)
	}

	// Missing, non-executable, directory, and empty must fail with ErrNotFound.
	for _, bad := range []string{"", "nonexec", "subdir", "definitely-missing-tool-xyz"} {
		if gotPath, err := LookPathEnriched(bad); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("LookPathEnriched(%q) = (%q, %v), want exec.ErrNotFound", bad, gotPath, err)
		}
	}

	// Verify sync.Once caches result even if PATH env mutates later.
	t.Setenv("PATH", "/totally/different")
	if cached := EnrichedPATH(); cached != enriched {
		t.Errorf("EnrichedPATH was not cached via sync.Once: got %q want %q", cached, enriched)
	}
}

func TestMergePathIntoEnviron(t *testing.T) {
	base := []string{"FOO=1", "PATH=/bin", "BAR=2", "PATH=/dup"}
	got := mergePathIntoEnviron(base, "/bin:/opt/homebrew/bin")
	want := []string{"FOO=1", "PATH=/bin:/opt/homebrew/bin", "BAR=2"}
	if !slices.Equal(got, want) {
		t.Fatalf("mergePathIntoEnviron:\ngot:  %v\nwant: %v", got, want)
	}

	// Adds PATH when missing.
	got2 := mergePathIntoEnviron([]string{"FOO=1"}, "/usr/bin")
	want2 := []string{"FOO=1", "PATH=/usr/bin"}
	if !slices.Equal(got2, want2) {
		t.Fatalf("mergePathIntoEnviron (missing PATH):\ngot:  %v\nwant: %v", got2, want2)
	}
}

func TestEnrichedEnvironConcurrentRaceFree(t *testing.T) {
	resetEnrichedPathCache()
	t.Cleanup(resetEnrichedPathCache)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			env := EnrichedEnviron()
			env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
			foundPath := false
			for _, kv := range env {
				if strings.HasPrefix(kv, "PATH=") {
					foundPath = true
					break
				}
			}
			if !foundPath {
				t.Errorf("goroutine %d: PATH missing from EnrichedEnviron", id)
			}
		}(i)
	}
	wg.Wait()
}
