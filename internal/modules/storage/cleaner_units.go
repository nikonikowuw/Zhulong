package storage

// Cleanup unit collection, file removal, watermark predicates, and summary helpers.

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"
)

// collectExportUnits collects expired exports, oldest first. Exports are exempt
// from .lock protection: they are user-requested temporary clips.
func (c *CleanerEngine) collectExportUnits(mediaDir string, ttl time.Duration, now time.Time) []pruneUnit {
	threshold := now.Add(-ttl)
	units := []pruneUnit{}

	walkMediaFiles(filepath.Join(mediaDir, "exports"), func(path string, d fs.DirEntry) {
		info, err := d.Info()
		if err != nil || !info.ModTime().Before(threshold) {
			return
		}

		file := candidateFile{path: path, size: info.Size(), modTime: info.ModTime()}
		units = append(units, pruneUnit{
			kind:   unitExport,
			files:  []candidateFile{file},
			size:   file.size,
			oldest: file.modTime,
			newest: file.modTime,
		})
	})

	return sortUnitsOldestFirst(units)
}

// collectGroupedUnits groups snapshots or recordings under dir by
// (directory, base prefix) and splits them into expired and unexpired queues.
func (c *CleanerEngine) collectGroupedUnits(
	dir string,
	kind pruneKind,
	ttl time.Duration,
	now time.Time,
) (expired []pruneUnit, unexpired []pruneUnit) {
	cutoff := now.Add(-ttl)
	groups := make(map[string]*pruneUnit)

	walkMediaFiles(dir, func(path string, d fs.DirEntry) {
		name := d.Name()
		info, err := d.Info()
		if err != nil {
			return
		}

		parentDir := filepath.Dir(path)
		prefix := mediaPrefix(name)
		if prefix == "" {
			return
		}
		key := parentDir + "\x00" + prefix

		unit := groups[key]
		if unit == nil {
			unit = &pruneUnit{kind: kind, id: prefix}
			groups[key] = unit
		}

		if strings.HasSuffix(name, lockMarkerSuffix) {
			// A lock sidecar protects the whole group but is not a media file.
			unit.protected = true
			return
		}

		file := candidateFile{path: path, size: info.Size(), modTime: info.ModTime()}
		unit.files = append(unit.files, file)
		unit.size += file.size
		if unit.oldest.IsZero() || file.modTime.Before(unit.oldest) {
			unit.oldest = file.modTime
		}
		if unit.newest.IsZero() || file.modTime.After(unit.newest) {
			unit.newest = file.modTime
		}
		if isCleanupProtected(name, path) {
			unit.protected = true
		}
	})

	expired = []pruneUnit{}
	unexpired = []pruneUnit{}
	for _, unit := range groups {
		if len(unit.files) == 0 {
			continue
		}
		if c.activeFileGrace > 0 && now.Sub(unit.newest) < c.activeFileGrace {
			// A group with a live file (snapshot being written or recording being
			// appended) is not a deletion candidate yet.
			continue
		}
		if unit.newest.Before(cutoff) {
			expired = append(expired, *unit)
			continue
		}
		unexpired = append(unexpired, *unit)
	}

	return sortUnitsOldestFirst(expired), sortUnitsOldestFirst(unexpired)
}

func (c *CleanerEngine) removeUnitFiles(unit pruneUnit, removeLock bool) (deleted int, freed int64, allGone bool) {
	allGone = true
	dirs := make(map[string]struct{}, len(unit.files))
	for _, file := range unit.files {
		err := c.fileRemover(file.path)
		switch {
		case err == nil:
			deleted++
			freed += file.size
		case os.IsNotExist(err):
			// Already gone; the unit can still be safely removed from the DB.
		default:
			allGone = false
			c.logger.Warn("failed to delete storage candidate file",
				zap.String("path", file.path),
				zap.Error(err),
			)
		}
		if removeLock && (err == nil || os.IsNotExist(err)) {
			c.removeLockSidecar(file.path + lockMarkerSuffix)
			if strings.HasSuffix(file.path, ".part") {
				c.removeLockSidecar(strings.TrimSuffix(file.path, ".part") + lockMarkerSuffix)
			}
		}
		dirs[filepath.Dir(file.path)] = struct{}{}
	}

	// Best effort: drop an empty parent directory. Siblings normally keep
	// it alive, so the error is deliberately discarded.
	for dir := range dirs {
		if err := os.Remove(dir); err != nil {
			// Intentionally ignore best-effort empty parent directory removal.
		}
	}
	return deleted, freed, allGone
}

func (c *CleanerEngine) removeLockSidecar(lockPath string) {
	if lockErr := c.fileRemover(lockPath); lockErr != nil && !os.IsNotExist(lockErr) {
		c.logger.Warn("failed to delete lock sidecar",
			zap.String("path", lockPath),
			zap.Error(lockErr),
		)
	}
}

func isManuallyLocked(unit pruneUnit) bool {
	for _, file := range unit.files {
		if strings.Contains(filepath.Base(file.path), lockedNameInfix) {
			return true
		}
	}
	return false
}

func (s *CleanupSummary) mergeOutcome(outcome pruneOutcome) {
	s.DeletedFiles += outcome.deleted
	s.FreedBytes += outcome.freed
	s.ProtectedFiles += outcome.protectedFiles
	s.ProtectedBytes += outcome.protectedBytes
	s.DeletedSnapshotIDs = append(s.DeletedSnapshotIDs, outcome.deletedSnapshotIDs...)
	s.DeletedAlarmIDs = append(s.DeletedAlarmIDs, outcome.deletedAlarmIDs...)
	s.DeletedAlarmClipIDs = append(s.DeletedAlarmClipIDs, outcome.deletedAlarmClipIDs...)
	s.DeletedAlarmFiles += outcome.deletedAlarmFiles
	s.DeletedAlarmBytes += outcome.deletedAlarmBytes
	if outcome.evictedAlarmUpTo != nil && (s.EvictedAlarmUpTo == nil || outcome.evictedAlarmUpTo.After(*s.EvictedAlarmUpTo)) {
		ts := *outcome.evictedAlarmUpTo
		s.EvictedAlarmUpTo = &ts
	}
}

// finish stamps the cycle outcome, duration, and completion time.
func (s *CleanupSummary) finish(startTime time.Time, status PruneStatus) {
	s.DurationMs = time.Since(startTime).Milliseconds()
	s.FinishedAt = time.Now().UTC()
	s.TargetStatus = status
}

func lowWatermarkTarget(low int) func(*FSStats) bool {
	if low < 0 {
		low = 0
	}
	if low > 100 {
		low = 100
	}

	return func(s *FSStats) bool {
		return s != nil && usagePercent(s) <= low
	}
}

// emergencyReserveInfeasible reports whether the configured emergency reserve
// exceeds or equals total volume capacity, making recovery by eviction impossible.
func emergencyReserveInfeasible(cfg *StorageConfig, totalBytes uint64) bool {
	return totalBytes > 0 && uint64(cfg.EmergencyStopMinMB)*1024*1024*5/4 >= totalBytes
}

// emergencyTarget must cover both gate trigger branches:
//  1. FreeBytes < EmergencyStopMinMB
//  2. usagePercent >= EmergencyStopPercent
//
// A free-only stop is not enough: a percent-triggered emergency can already
// satisfy the free target while usage is still above the emergency line, and
// the gate would never clear. Stopping below the high watermark also avoids an
// immediate warning-cycle chain.
func emergencyTarget(cfg *StorageConfig, totalBytes uint64) func(*FSStats) bool {
	freeTarget := uint64(cfg.EmergencyStopMinMB) * 1024 * 1024 * 5 / 4
	if emergencyReserveInfeasible(cfg, totalBytes) {
		return func(*FSStats) bool { return true }
	}
	if cap := totalBytes * 9 / 10; cap > 0 && freeTarget > cap {
		freeTarget = cap
	}

	usageTarget := cfg.HighWatermarkPercent
	if usageTarget < 1 || usageTarget > 100 {
		usageTarget = 100
	}

	return func(s *FSStats) bool {
		return s != nil && s.FreeBytes >= freeTarget && usagePercent(s) < usageTarget
	}
}

func appendUnique(ids []string, id string) []string {
	if id == "" {
		return ids
	}
	if slices.Contains(ids, id) {
		return ids
	}

	return append(ids, id)
}

// mediaPrefix derives the grouping key from a file name:
// "01J8XYZ_crop.jpg" → "01J8XYZ"; "alarm.jpg.lock" → "alarm"; "evt-01.mp4.part" → "evt-01".
func mediaPrefix(name string) string {
	stripped := strings.TrimSuffix(name, lockMarkerSuffix)
	stripped = strings.TrimSuffix(stripped, ".part")
	ext := filepath.Ext(stripped)
	base := strings.TrimSuffix(stripped, ext)
	prefix := strings.SplitN(base, "_", 2)[0]

	return strings.TrimSpace(prefix)
}

// isCleanupProtected reports whether a media file must survive cleanup.
//
// Two markers count: a name carrying the ".lock" suffix or the "_locked" infix,
// and a sibling "<name>.lock" sidecar that an operator or the alert pipeline
// dropped next to the evidence.
func isCleanupProtected(name, path string) bool {
	if strings.HasSuffix(name, lockMarkerSuffix) || strings.Contains(name, lockedNameInfix) {
		return true
	}

	// Anything other than a clean "not exists" protects the file: a permission
	// error while looking for the marker must not turn into deleting evidence.
	_, err := os.Lstat(path + lockMarkerSuffix)
	if !os.IsNotExist(err) {
		return true
	}
	if strings.HasSuffix(name, ".part") {
		_, partErr := os.Lstat(strings.TrimSuffix(path, ".part") + lockMarkerSuffix)
		return !os.IsNotExist(partErr)
	}
	return false
}

// walkMediaFiles visits every regular file under root.
//
// Walk errors are deliberately ignored: a missing or unreadable subtree simply
// contributes no candidates, and the prune cycle reports its own outcome.
func walkMediaFiles(root string, visit func(path string, d fs.DirEntry)) {
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}

		visit(path, d)
		return nil
	}); err != nil {
		// Walk errors are intentionally ignored: a missing or unreadable subtree simply
		// contributes no candidates, and the prune cycle reports its own outcome.
	}
}

// sortUnitsOldestFirst orders units by their oldest member mtime.
func sortUnitsOldestFirst(units []pruneUnit) []pruneUnit {
	slices.SortStableFunc(units, func(a, b pruneUnit) int {
		return a.oldest.Compare(b.oldest)
	})

	return units
}
