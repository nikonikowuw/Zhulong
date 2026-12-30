package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
)

type stubAlarmHelper struct {
	alarmClips map[string]string
	clipRefs   map[string][]string
	lookupErr  error
	refErr     error
}

func (s *stubAlarmHelper) AlarmClipIDs(_ context.Context, alarmIDs []string) (map[string]string, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	out := make(map[string]string)
	for _, id := range alarmIDs {
		if clipID, ok := s.alarmClips[id]; ok {
			out[id] = clipID
		}
	}
	return out, nil
}

func (s *stubAlarmHelper) ReferencedClipIDs(_ context.Context, clipIDs []string, excluded map[string]bool) (map[string]bool, error) {
	if s.refErr != nil {
		return nil, s.refErr
	}
	out := make(map[string]bool)
	for _, clipID := range clipIDs {
		for _, alarmID := range s.clipRefs[clipID] {
			if !excluded[alarmID] {
				out[clipID] = true
				break
			}
		}
	}
	return out, nil
}

func recordingFile(t *testing.T, mediaDir, name string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(mediaDir, "recordings", "cam-01", "2026-11-04")
	mustMkdirAll(t, dir)
	path := filepath.Join(dir, name)
	mustWriteFile(t, path, []byte("video-bytes"))
	mustSetModTime(t, path, time.Now().Add(-age))
	return path
}

func lockedSidecar(t *testing.T, path string) string {
	t.Helper()
	lock := path + lockMarkerSuffix
	mustWriteFile(t, lock, nil)
	return lock
}

func emergencyConfig() *StorageConfig {
	return &StorageConfig{
		RecordingsRetentionDays: 30,
		SnapshotsRetentionDays:  30,
		ExportsRetentionHours:   24,
		HighWatermarkPercent:    90,
		LowWatermarkPercent:     80,
		EmergencyStopPercent:    95,
		EmergencyStopMinMB:      2048,
	}
}

func TestCleaner_Phase3EvictsOldestAlarmsAndExclusiveClipUntilTargetReached(t *testing.T) {
	mediaDir := t.TempDir()
	// Two alarms: old alarm owns exclusive clip "clipA"; newer alarm stays intact.
	oldImg := snapshotFile(t, mediaDir, "almOld.jpg", 48*time.Hour)
	oldLock := lockedSidecar(t, oldImg)
	oldClip := recordingFile(t, mediaDir, "evt-clipA.mp4", 47*time.Hour)
	oldClipLock := lockedSidecar(t, oldClip)

	newImg := snapshotFile(t, mediaDir, "almNew.jpg", 2*time.Hour)
	newLock := lockedSidecar(t, newImg)

	// Start in emergency pressure; recover as soon as the exclusive clip is dropped.
	var probeCount int
	zero := time.Duration(0)
	inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
	cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
		BatchSleep:      &zero,
		ActiveFileGrace: &zero,
		CapacityProbe: func(string) (*FSStats, error) {
			probeCount++
			if _, err := os.Stat(oldClip); os.IsNotExist(err) {
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 85 * testGB, FreeBytes: 15 * testGB}, nil
			}
			return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
		},
	})
	cleaner.SetEvidenceGuard(func(_ context.Context, ids []string) (map[string]bool, error) {
		out := map[string]bool{}
		for _, id := range ids {
			if id == "almOld" || id == "almNew" {
				out[id] = true
			}
		}
		return out, nil
	})
	cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{
		alarmClips: map[string]string{"almOld": "clipA"},
		clipRefs:   map[string][]string{"clipA": {"almOld"}},
	})

	summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
	if err != nil {
		t.Fatalf("RunPrune: %v", err)
	}
	if summary.StopReason != PruneStopTargetReached {
		t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopTargetReached)
	}
	if !slices.Equal(summary.DeletedAlarmIDs, []string{"almOld"}) {
		t.Fatalf("DeletedAlarmIDs = %v, want [almOld]", summary.DeletedAlarmIDs)
	}
	if !slices.Equal(summary.DeletedAlarmClipIDs, []string{"clipA"}) {
		t.Fatalf("DeletedAlarmClipIDs = %v, want [clipA]", summary.DeletedAlarmClipIDs)
	}
	for _, gone := range []string{oldImg, oldLock, oldClip, oldClipLock} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, err=%v", gone, err)
		}
	}
	for _, kept := range []string{newImg, newLock} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected newer alarm file %s to survive, err=%v", kept, err)
		}
	}
	if probeCount == 0 {
		t.Fatal("expected capacity probe to be called")
	}
	if summary.EvictedAlarmUpTo == nil {
		t.Fatal("expected EvictedAlarmUpTo to be set")
	}
	info, err := os.Stat(newImg)
	if err != nil {
		t.Fatalf("stat surviving alarm image: %v", err)
	}
	if !summary.EvictedAlarmUpTo.Equal(summary.EvictedAlarmUpTo.UTC()) {
		t.Fatalf("EvictedAlarmUpTo = %v, want UTC", summary.EvictedAlarmUpTo)
	}
	if !summary.EvictedAlarmUpTo.Before(info.ModTime()) {
		t.Fatalf("EvictedAlarmUpTo (%v) should precede surviving alarm mtime (%v)", summary.EvictedAlarmUpTo, info.ModTime())
	}
}

func TestCleaner_Phase3SkipsNonEmergencyTriggers(t *testing.T) {
	for _, trigger := range []PruneTrigger{PruneTriggerWatermark, PruneTriggerManual} {
		t.Run(string(trigger), func(t *testing.T) {
			mediaDir := t.TempDir()
			img := snapshotFile(t, mediaDir, "alm1.jpg", 48*time.Hour)
			lockedSidecar(t, img)

			zero := time.Duration(0)
			inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
			cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
				BatchSleep:      &zero,
				ActiveFileGrace: &zero,
				CapacityProbe: func(string) (*FSStats, error) {
					return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
				},
			})
			cleaner.SetEvidenceGuard(func(_ context.Context, _ []string) (map[string]bool, error) {
				return map[string]bool{"alm1": true}, nil
			})

			summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), trigger)
			if err != nil {
				t.Fatalf("RunPrune: %v", err)
			}
			if _, err := os.Stat(img); err != nil {
				t.Fatalf("expected alarm file to survive under %s, err=%v", trigger, err)
			}
			if len(summary.DeletedAlarmIDs) != 0 {
				t.Fatalf("expected no evicted alarms under %s, got %v", trigger, summary.DeletedAlarmIDs)
			}
		})
	}
}

func TestCleaner_Phase3KeepsManuallyLockedAndNonAlarmLockedSnapshots(t *testing.T) {
	mediaDir := t.TempDir()
	manualImg := snapshotFile(t, mediaDir, "almManual_locked.jpg", 72*time.Hour)
	manualImgLock := lockedSidecar(t, manualImg)
	manualClip := recordingFile(t, mediaDir, "evt-clipManual_locked.mp4", 72*time.Hour)
	manualClipLock := lockedSidecar(t, manualClip)

	nonAlarmLocked := snapshotFile(t, mediaDir, "capOperator.jpg", 72*time.Hour)
	nonAlarmLock := lockedSidecar(t, nonAlarmLocked)

	autoAlarm := snapshotFile(t, mediaDir, "almAuto.jpg", 48*time.Hour)
	autoLock := lockedSidecar(t, autoAlarm)

	zero := time.Duration(0)
	inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
	cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
		BatchSleep:      &zero,
		ActiveFileGrace: &zero,
		CapacityProbe: func(string) (*FSStats, error) {
			return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
		},
	})
	cleaner.SetEvidenceGuard(func(_ context.Context, ids []string) (map[string]bool, error) {
		out := map[string]bool{}
		for _, id := range ids {
			if id == "almManual" || id == "almAuto" {
				out[id] = true
			}
		}
		return out, nil
	})
	cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{})

	summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
	if err != nil {
		t.Fatalf("RunPrune: %v", err)
	}
	if summary.StopReason != PruneStopCandidatesExhausted {
		t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopCandidatesExhausted)
	}
	if !slices.Equal(summary.DeletedAlarmIDs, []string{"almAuto"}) {
		t.Fatalf("DeletedAlarmIDs = %v, want [almAuto]", summary.DeletedAlarmIDs)
	}
	for _, gone := range []string{autoAlarm, autoLock} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s deleted, err=%v", gone, err)
		}
	}
	for _, kept := range []string{manualImg, manualImgLock, manualClip, manualClipLock, nonAlarmLocked, nonAlarmLock} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to survive, err=%v", kept, err)
		}
	}
}

func TestCleaner_Phase3RespectsSharedClipAndHelperErrors(t *testing.T) {
	t.Run("shared clip kept while newer alarm still references it", func(t *testing.T) {
		mediaDir := t.TempDir()
		oldImg := snapshotFile(t, mediaDir, "almOld.jpg", 48*time.Hour)
		lockedSidecar(t, oldImg)
		newImg := snapshotFile(t, mediaDir, "almNew.jpg", 2*time.Hour)
		lockedSidecar(t, newImg)
		sharedClip := recordingFile(t, mediaDir, "evt-shared1.mp4", 47*time.Hour)
		lockedSidecar(t, sharedClip)

		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				// Stop immediately after oldImg is evicted so newImg remains alive.
				if _, err := os.Stat(oldImg); os.IsNotExist(err) {
					return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 85 * testGB, FreeBytes: 15 * testGB}, nil
				}
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.SetEvidenceGuard(func(_ context.Context, ids []string) (map[string]bool, error) {
			out := map[string]bool{}
			for _, id := range ids {
				if id == "almOld" || id == "almNew" {
					out[id] = true
				}
			}
			return out, nil
		})
		cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{
			alarmClips: map[string]string{"almOld": "shared1", "almNew": "shared1"},
			clipRefs:   map[string][]string{"shared1": {"almOld", "almNew"}},
		})

		summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if _, err := os.Stat(sharedClip); err != nil {
			t.Fatalf("shared clip must survive while almNew references it: %v", err)
		}
		if len(summary.DeletedAlarmClipIDs) != 0 {
			t.Fatalf("expected no deleted clips, got %v", summary.DeletedAlarmClipIDs)
		}
	})

	t.Run("clip reference guard error fails closed", func(t *testing.T) {
		mediaDir := t.TempDir()
		oldImg := snapshotFile(t, mediaDir, "almOld.jpg", 48*time.Hour)
		lockedSidecar(t, oldImg)
		clip := recordingFile(t, mediaDir, "evt-clipErr.mp4", 47*time.Hour)
		lockedSidecar(t, clip)

		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.SetEvidenceGuard(func(_ context.Context, _ []string) (map[string]bool, error) {
			return map[string]bool{"almOld": true}, nil
		})
		cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{
			alarmClips: map[string]string{"almOld": "clipErr"},
			refErr:     errors.New("db busy"),
		})

		summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if summary.StopReason != PruneStopCandidatesExhausted {
			t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopCandidatesExhausted)
		}
		if len(summary.DeletedAlarmClipIDs) != 0 {
			t.Fatalf("expected no deleted clips when reference check errors, got %v", summary.DeletedAlarmClipIDs)
		}
		if _, err := os.Stat(clip); err != nil {
			t.Fatalf("clip must survive when reference check errors: %v", err)
		}
	})

	t.Run("AlarmClipIDs error skips inline delete while fallback still protects shared clip", func(t *testing.T) {
		mediaDir := t.TempDir()
		oldImg := snapshotFile(t, mediaDir, "almOld.jpg", 48*time.Hour)
		lockedSidecar(t, oldImg)
		sharedClip := recordingFile(t, mediaDir, "evt-sharedErr.mp4", 47*time.Hour)
		lockedSidecar(t, sharedClip)
		orphanClip := recordingFile(t, mediaDir, "evt-orphanErr.mp4", 46*time.Hour)
		orphanLock := lockedSidecar(t, orphanClip)

		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.SetEvidenceGuard(func(_ context.Context, _ []string) (map[string]bool, error) {
			return map[string]bool{"almOld": true}, nil
		})
		cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{
			lookupErr: errors.New("lookup failed"),
			clipRefs:  map[string][]string{"sharedErr": {"almNew"}},
		})

		summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if !slices.Equal(summary.DeletedAlarmIDs, []string{"almOld"}) {
			t.Fatalf("DeletedAlarmIDs = %v, want [almOld]", summary.DeletedAlarmIDs)
		}
		if _, err := os.Stat(sharedClip); err != nil {
			t.Fatalf("shared clip must survive fallback reference guard: %v", err)
		}
		for _, gone := range []string{orphanClip, orphanLock} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("expected orphan %s to be deleted by fallback sweep, err=%v", gone, err)
			}
		}
		if !slices.Equal(summary.DeletedAlarmClipIDs, []string{"orphanErr"}) {
			t.Fatalf("DeletedAlarmClipIDs = %v, want [orphanErr]", summary.DeletedAlarmClipIDs)
		}
	})
}

func TestCleaner_Phase3SkippedWhenPhase2ProbeFails(t *testing.T) {
	mediaDir := t.TempDir()
	// One unprotected unexpired recording (Phase 2 candidate) and one locked alarm.
	normalRec := recordingFile(t, mediaDir, "normal.mp4", 24*time.Hour)
	alarmImg := snapshotFile(t, mediaDir, "alm1.jpg", 48*time.Hour)
	alarmLock := lockedSidecar(t, alarmImg)

	calls := 0
	zero := time.Duration(0)
	inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
	cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
		BatchSleep:      &zero,
		ActiveFileGrace: &zero,
		CapacityProbe: func(string) (*FSStats, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("transient statfs error")
			}
			return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
		},
	})
	cleaner.SetEvidenceGuard(func(_ context.Context, _ []string) (map[string]bool, error) {
		return map[string]bool{"alm1": true}, nil
	})

	summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
	if err != nil {
		t.Fatalf("RunPrune: %v", err)
	}
	if summary.StopReason != PruneStopCandidatesExhausted {
		t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopCandidatesExhausted)
	}
	if calls != 1 {
		t.Fatalf("expected Phase 3 not to probe after Phase 2 probe failure, calls=%d", calls)
	}
	for _, kept := range []string{normalRec, alarmImg, alarmLock} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to survive after Phase 2 probe failure, err=%v", kept, err)
		}
	}
	if len(summary.DeletedAlarmIDs) != 0 {
		t.Fatalf("expected no evicted alarms, got %v", summary.DeletedAlarmIDs)
	}
}

func TestCleaner_Phase3RemovesPartClipLockSidecar(t *testing.T) {
	mediaDir := t.TempDir()
	dir := filepath.Join(mediaDir, "recordings", "cam-01", "2026-11-04")
	mustMkdirAll(t, dir)
	partPath := filepath.Join(dir, "evt-part1.mp4.part")
	mustWriteFile(t, partPath, []byte("partial-video"))
	mustSetModTime(t, partPath, time.Now().Add(-48*time.Hour))
	mp4Lock := filepath.Join(dir, "evt-part1.mp4"+lockMarkerSuffix)
	mustWriteFile(t, mp4Lock, nil)

	zero := time.Duration(0)
	inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
	cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
		BatchSleep:      &zero,
		ActiveFileGrace: &zero,
		CapacityProbe: func(string) (*FSStats, error) {
			return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
		},
	})
	cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{})

	summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
	if err != nil {
		t.Fatalf("RunPrune: %v", err)
	}
	if !slices.Equal(summary.DeletedAlarmClipIDs, []string{"part1"}) {
		t.Fatalf("DeletedAlarmClipIDs = %v, want [part1]", summary.DeletedAlarmClipIDs)
	}
	for _, gone := range []string{partPath, mp4Lock} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, err=%v", gone, err)
		}
	}
}

func TestCleaner_Phase3EvidenceGuardEdgeCasesAndOrphanFallback(t *testing.T) {
	t.Run("evidenceGuard nil skips snapshots and still sweeps orphan clips", func(t *testing.T) {
		mediaDir := t.TempDir()
		img := snapshotFile(t, mediaDir, "alm1.jpg", 48*time.Hour)
		imgLock := lockedSidecar(t, img)
		orphan := recordingFile(t, mediaDir, "evt-orphan1.mp4", 47*time.Hour)
		orphanLock := lockedSidecar(t, orphan)

		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				if _, err := os.Stat(orphan); os.IsNotExist(err) {
					return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 85 * testGB, FreeBytes: 15 * testGB}, nil
				}
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{})

		summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if summary.StopReason != PruneStopTargetReached {
			t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopTargetReached)
		}
		for _, kept := range []string{img, imgLock} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("expected %s to survive when evidenceGuard is nil, err=%v", kept, err)
			}
		}
		for _, gone := range []string{orphan, orphanLock} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("expected orphan %s deleted, err=%v", gone, err)
			}
		}
	})

	t.Run("evidenceGuard error stops snapshot eviction", func(t *testing.T) {
		mediaDir := t.TempDir()
		img := snapshotFile(t, mediaDir, "alm1.jpg", 48*time.Hour)
		imgLock := lockedSidecar(t, img)

		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.SetEvidenceGuard(func(_ context.Context, _ []string) (map[string]bool, error) {
			return nil, errors.New("db unavailable")
		})

		summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if summary.StopReason != PruneStopCandidatesExhausted {
			t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopCandidatesExhausted)
		}
		for _, kept := range []string{img, imgLock} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("expected %s to survive on guard error, err=%v", kept, err)
			}
		}
		if len(summary.DeletedAlarmIDs) != 0 {
			t.Fatalf("expected no evicted alarms, got %v", summary.DeletedAlarmIDs)
		}
	})

	t.Run("partial delete failure keeps alarm ID and clip intact; lock delete failure still completes", func(t *testing.T) {
		mediaDir := t.TempDir()
		failImg := snapshotFile(t, mediaDir, "almFail.jpg", 48*time.Hour)
		lockedSidecar(t, failImg)
		failClip := recordingFile(t, mediaDir, "evt-failClip.mp4", 47*time.Hour)
		lockedSidecar(t, failClip)

		lockFailImg := snapshotFile(t, mediaDir, "almLockFail.jpg", 46*time.Hour)
		lockFailSidecar := lockedSidecar(t, lockFailImg)

		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.fileRemover = func(path string) error {
			if path == failImg || path == lockFailSidecar {
				return errors.New("permission denied")
			}
			return os.Remove(path)
		}
		cleaner.SetEvidenceGuard(func(_ context.Context, ids []string) (map[string]bool, error) {
			out := map[string]bool{}
			for _, id := range ids {
				if id == "almFail" || id == "almLockFail" {
					out[id] = true
				}
			}
			return out, nil
		})
		cleaner.SetEmergencyAlarmHelper(&stubAlarmHelper{
			alarmClips: map[string]string{"almFail": "failClip"},
			clipRefs:   map[string][]string{"failClip": {"almFail"}},
		})

		summary, err := cleaner.RunPrune(context.Background(), mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if !slices.Equal(summary.DeletedAlarmIDs, []string{"almLockFail"}) {
			t.Fatalf("DeletedAlarmIDs = %v, want [almLockFail]", summary.DeletedAlarmIDs)
		}
		if len(summary.DeletedAlarmClipIDs) != 0 {
			t.Fatalf("expected failClip to survive when almFail deletion failed, got %v", summary.DeletedAlarmClipIDs)
		}
		if _, err := os.Stat(failClip); err != nil {
			t.Fatalf("failClip must survive when almFail could not be deleted: %v", err)
		}
		if summary.EvictedAlarmUpTo == nil {
			t.Fatal("expected EvictedAlarmUpTo to reflect almLockFail")
		}
	})

	t.Run("context cancel interrupts Phase 3 batchSleep", func(t *testing.T) {
		mediaDir := t.TempDir()
		img1 := snapshotFile(t, mediaDir, "alm1.jpg", 48*time.Hour)
		lockedSidecar(t, img1)
		img2 := snapshotFile(t, mediaDir, "alm2.jpg", 47*time.Hour)
		lockedSidecar(t, img2)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		longSleep := 5 * time.Second
		zero := time.Duration(0)
		inspector := &mockInspector{stats: FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}}
		cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
			BatchSize:       1,
			BatchSleep:      &zero,
			ActiveFileGrace: &zero,
			CapacityProbe: func(string) (*FSStats, error) {
				return &FSStats{TotalBytes: 100 * testGB, UsedBytes: 96 * testGB, FreeBytes: 4 * testGB}, nil
			},
		})
		cleaner.fileRemover = func(path string) error {
			err := os.Remove(path)
			if path == img1 {
				// Phase 2 never deletes locked alarms, so this triggers strictly in Phase 3.
				cleaner.batchSleep = longSleep
				cancel()
			}
			return err
		}
		cleaner.SetEvidenceGuard(func(_ context.Context, ids []string) (map[string]bool, error) {
			out := map[string]bool{}
			for _, id := range ids {
				if id == "alm1" || id == "alm2" {
					out[id] = true
				}
			}
			return out, nil
		})

		start := time.Now()
		summary, err := cleaner.RunPrune(ctx, mediaDir, emergencyConfig(), PruneTriggerEmergency)
		if err != nil {
			t.Fatalf("RunPrune: %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("expected cancellation to interrupt batchSleep quickly, took %v", elapsed)
		}
		if summary.StopReason != PruneStopContextCanceled {
			t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopContextCanceled)
		}
	})
}

func TestCleaner_Phase3SkipsWhenEmergencyReserveInfeasible(t *testing.T) {
	mediaDir := t.TempDir()
	img := snapshotFile(t, mediaDir, "alm1.jpg", 48*time.Hour)
	lockedSidecar(t, img)

	cfg := emergencyConfig()
	cfg.EmergencyStopMinMB = 2048 // > total volume 1 GiB
	zero := time.Duration(0)
	inspector := &mockInspector{stats: FSStats{TotalBytes: 1 * testGB, UsedBytes: 950 * 1024 * 1024, FreeBytes: 50 * 1024 * 1024}}
	cleaner := NewCleanerEngine(inspector, zap.NewNop(), CleanerOptions{
		BatchSleep:      &zero,
		ActiveFileGrace: &zero,
	})
	cleaner.SetEvidenceGuard(func(_ context.Context, _ []string) (map[string]bool, error) {
		return map[string]bool{"alm1": true}, nil
	})

	summary, err := cleaner.RunPrune(context.Background(), mediaDir, cfg, PruneTriggerEmergency)
	if err != nil {
		t.Fatalf("RunPrune: %v", err)
	}
	if summary.StopReason != PruneStopCandidatesExhausted {
		t.Fatalf("StopReason = %s, want %s", summary.StopReason, PruneStopCandidatesExhausted)
	}
	if _, err := os.Stat(img); err != nil {
		t.Fatalf("expected alarm file to survive when reserve is infeasible: %v", err)
	}
}
