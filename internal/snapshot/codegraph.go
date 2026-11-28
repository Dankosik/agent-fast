package snapshot

import (
	"os"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// Explicit CodeGraph tri-state + worktree fallback (0 subprocesses)
// ---------------------------------------------------------------------------

func probeCodeGraphDB(absDir string, meta *gitMeta) (found bool, dbMtime int64, dbMtimeNano int64, mainIndexed bool) {
	found, dbMtime, dbMtimeNano = findCodeGraphDB(absDir)
	if !found && meta != nil && meta.gitRoot != "" && !samePath(absDir, meta.gitRoot) {
		found, dbMtime, dbMtimeNano = findCodeGraphDB(meta.gitRoot)
	}
	if found {
		return true, dbMtime, dbMtimeNano, false
	}
	if meta != nil && meta.isWorktree && meta.mainWorktree != "" && !samePath(meta.mainWorktree, meta.gitRoot) {
		if mainFound, _, _ := findCodeGraphDB(meta.mainWorktree); mainFound {
			return false, 0, 0, true
		}
	}
	return false, 0, 0, false
}

func formatCodeGraphStatus(meta *gitMeta, found bool, dbMtime int64, mainIndexed bool, headCommitTime int64) string {
	return formatCodeGraphStatusDetailed(meta, found, dbMtime, 0, mainIndexed, headCommitTime)
}

func formatCodeGraphStatusDetailed(meta *gitMeta, found bool, dbMtime int64, dbMtimeNano int64, mainIndexed bool, headCommitTime int64) string {
	if found {
		if meta == nil || meta.isUnborn {
			return "codegraph: ready"
		}
		if headCommitTime == 0 {
			return "codegraph: present (status unknown)"
		}
		headFresh := true
		if meta.headMtimeNano > 0 && dbMtimeNano > 0 {
			headFresh = dbMtimeNano >= meta.headMtimeNano
		} else if meta.headMtime > 0 {
			headFresh = dbMtime >= meta.headMtime
		}
		if dbMtime >= headCommitTime && headFresh {
			return "codegraph: ready"
		}
		return "codegraph: stale (run 'codegraph sync' or use rg)"
	}
	if mainIndexed {
		return "codegraph: none in worktree (main repo indexed)"
	}
	if meta == nil {
		return ""
	}
	return "codegraph: none"
}

func probeCodeGraph(absDir string, meta *gitMeta, headCommitTime int64) string {
	found, dbMtime, dbMtimeNano, mainIndexed := probeCodeGraphDB(absDir, meta)
	return formatCodeGraphStatusDetailed(meta, found, dbMtime, dbMtimeNano, mainIndexed, headCommitTime)
}

func findCodeGraphDB(root string) (bool, int64, int64) {
	for _, sub := range []string{".codegraph", ".codegraph-wsl"} {
		cgDir := filepath.Join(root, sub)
		entries, err := os.ReadDir(cgDir)
		if err != nil {
			continue
		}
		found := false
		var maxMtime int64
		var maxMtimeNano int64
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
			if mtn := info.ModTime().UnixNano(); mtn > maxMtimeNano {
				maxMtimeNano = mtn
			}
			// Account for SQLite WAL writes when a sibling -wal file is non-empty and newer.
			if walInfo, err := os.Stat(filepath.Join(cgDir, name+"-wal")); err == nil && !walInfo.IsDir() && walInfo.Size() > 0 {
				if mt := walInfo.ModTime().Unix(); mt > maxMtime {
					maxMtime = mt
				}
				if mtn := walInfo.ModTime().UnixNano(); mtn > maxMtimeNano {
					maxMtimeNano = mtn
				}
			}
		}
		if found {
			return true, maxMtime, maxMtimeNano
		}
	}
	return false, 0, 0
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
