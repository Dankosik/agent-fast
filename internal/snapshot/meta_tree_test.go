package snapshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeTreeFilterBeforeSlice(t *testing.T) {
	dir := t.TempDir()
	// Create 26 real directories + 5 ignored directories + .DS_Store.
	for i := 1; i <= 26; i++ {
		if err := os.MkdirAll(filepath.Join(dir, fmt.Sprintf("dir-%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, ign := range []string{"node_modules", "dist", "target", ".cache", ".git"} {
		if err := os.MkdirAll(filepath.Join(dir, ign), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(dir, ".DS_Store"), "junk")

	info := probeTree(context.Background(), dir, AgentCodex, false)
	if len(info.dirs) != 24 {
		t.Fatalf("expected 24 probed dirs, got %d", len(info.dirs))
	}
	if info.omittedDirs != 2 {
		t.Fatalf("expected exact omittedDirs=2 (excluding ignored dirs), got %d", info.omittedDirs)
	}
	if len(info.files) != 0 {
		t.Fatalf("expected .DS_Store to be filtered out, got files=%v", info.files)
	}

	rendered := formatTree(info, 2000, false)
	if !strings.Contains(rendered, "+2 more dirs") {
		t.Fatalf("expected exact '+2 more dirs' in rendered tree, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "node_modules") || strings.Contains(rendered, ".DS_Store") {
		t.Fatalf("ignored entries leaked into tree:\n%s", rendered)
	}
}

func TestCargoWorkspaceMembersParser(t *testing.T) {
	isWS, members := parseCargoWorkspaceMembers(`
[workspace]
resolver = "2"
# members = ["commented-out"]
members = [
    "crates/api",
    'crates/auth', # inline comment
    "crates/core",
]

[workspace.dependencies]
serde = "1.0"
`)
	if !isWS {
		t.Fatal("expected isWorkspace=true")
	}
	want := "crates/api,crates/auth,crates/core"
	if strings.Join(members, ",") != want {
		t.Fatalf("members = %v, want %s", members, want)
	}

	isWS2, members2 := parseCargoWorkspaceMembers("[package]\nname = \"solo\"\n")
	if isWS2 || len(members2) != 0 {
		t.Fatalf("expected non-workspace crate, got isWS=%v members=%v", isWS2, members2)
	}
}

func TestNodePackageManagerDetection(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name: "bun lock with workspaces",
			files: map[string]string{
				"package.json": `{"workspaces":["packages/*"],"scripts":{"test":"bun test"}}`,
				"bun.lock":     "",
			},
			want: "node: bun (workspace) | scripts: test",
		},
		{
			name: "yarn lock",
			files: map[string]string{
				"package.json": `{"scripts":{"build":"tsc"}}`,
				"yarn.lock":    "",
			},
			want: "node: yarn | scripts: build",
		},
		{
			name: "packageManager fallback",
			files: map[string]string{
				"package.json": `{"packageManager":"pnpm@9.1.0","scripts":{"lint":"eslint"}}`,
			},
			want: "node: pnpm | scripts: lint",
		},
		{
			name: "npm default",
			files: map[string]string{
				"package.json":      `{"scripts":{"dev":"next dev"}}`,
				"package-lock.json": "{}",
			},
			want: "node: npm | scripts: dev",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			for name, body := range tc.files {
				writeTestFile(t, filepath.Join(d, name), body)
			}
			got := probeNodeMeta([]string{d})
			if got != tc.want {
				t.Fatalf("probeNodeMeta() = %q, want %q", got, tc.want)
			}
		})
	}
}
