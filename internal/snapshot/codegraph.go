package snapshot

import (
	"os"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// Explicit CodeGraph tri-state + worktree fallback (0 subprocesses)
// ---------------------------------------------------------------------------

func probeCodeGraph(absDir string, meta *gitMeta, headCommitTime int64) string {
	found, dbMtime := findCodeGraphDB(absDir)
	if !found && meta != nil && meta.gitRoot != "" && !samePath(absDir, meta.gitRoot) {
		found, dbMtime = findCodeGraphDB(meta.gitRoot)
	}
	if found {
		if headCommitTime == 0 || dbMtime >= headCommitTime {
			return "codegraph: ready (use codegraph_explore or 'codegraph explore')"
		}
		return "codegraph: stale (run 'codegraph sync' or use rg)"
	}

	if meta != nil && meta.isWorktree && meta.mainWorktree != "" && !samePath(meta.mainWorktree, meta.gitRoot) {
		if mainFound, _ := findCodeGraphDB(meta.mainWorktree); mainFound {
			return "codegraph: none in worktree (main repo indexed)"
		}
	}
	return "codegraph: none"
}

func findCodeGraphDB(root string) (bool, int64) {
	for _, sub := range []string{".codegraph", ".codegraph-wsl"} {
		cgDir := filepath.Join(root, sub)
		entries, err := os.ReadDir(cgDir)
		if err != nil {
			continue
		}
		found := false
		var maxMtime int64
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !isCodeGraphDBName(name) {
				continue
			}
			info, err := e.Info()
			if err != nil || info.IsDir() || info.Size() <= 0 {
				continue
			}
			found = true
			if mt := info.ModTime().Unix(); mt > maxMtime {
				maxMtime = mt
			}
			// Account for SQLite WAL writes when a sibling -wal file is non-empty and newer.
			if walInfo, err := os.Stat(filepath.Join(cgDir, name+"-wal")); err == nil && !walInfo.IsDir() && walInfo.Size() > 0 {
				if mt := walInfo.ModTime().Unix(); mt > maxMtime {
					maxMtime = mt
				}
			}
		}
		if found {
			return true, maxMtime
		}
	}
	return false, 0
}

func isCodeGraphDBName(name string) bool {
	lo := strings.ToLower(name)
	for _, ignoreSuffix := range []string{".log", ".lock", ".tmp", ".txt", ".json", "-wal", "-shm", "-journal"} {
		if strings.HasSuffix(lo, ignoreSuffix) {
			return false
		}
	}
	if strings.HasSuffix(lo, ".db") {
		return true
	}
	if strings.Contains(lo, ".sqlite") {
		return true
	}
	if strings.HasPrefix(lo, "graph") {
		return true
	}
	return false
}
