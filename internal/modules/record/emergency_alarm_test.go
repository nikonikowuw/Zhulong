package record_test

import (
	"context"
	"testing"
	"time"
)

func TestStoreEmergencyAlarmHelpersAndDelete(t *testing.T) {
	store, dbStore, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	ids1 := seedRecordRows(t, store, "cam_01", time.Now().UTC().Add(-48*time.Hour))
	ids2 := seedRecordRows(t, store, "cam_01", time.Now().UTC().Add(-24*time.Hour))

	// Insert matching event_clips rows so FK constraints pass when setting clip_id.
	if err := dbStore.DB().Exec(
		`INSERT INTO event_clips (id, camera_id, path, status, started_at) VALUES (?, ?, ?, 'completed', ?)`,
		"clip-shared", "cam_01", "recordings/cam_01/2026-11-04/evt-clip-shared.mp4", time.Now().UTC(),
	).Error; err != nil {
		t.Fatalf("insert clip: %v", err)
	}
	if err := dbStore.DB().Exec(
		`UPDATE alarms SET clip_id = ? WHERE id IN (?, ?)`,
		"clip-shared", ids1.alarmID, ids2.alarmID,
	).Error; err != nil {
		t.Fatalf("link alarms to clip: %v", err)
	}

	clipMap, err := store.AlarmClipIDs(ctx, []string{ids1.alarmID, ids2.alarmID, "missing"})
	if err != nil {
		t.Fatalf("AlarmClipIDs: %v", err)
	}
	if clipMap[ids1.alarmID] != "clip-shared" || clipMap[ids2.alarmID] != "clip-shared" || len(clipMap) != 2 {
		t.Fatalf("unexpected clipMap: %v", clipMap)
	}

	refs, err := store.ReferencedClipIDs(ctx, []string{"clip-shared"}, map[string]bool{ids1.alarmID: true})
	if err != nil {
		t.Fatalf("ReferencedClipIDs partial exclude: %v", err)
	}
	if !refs["clip-shared"] {
		t.Fatal("expected clip-shared to remain referenced while ids2.alarmID is not excluded")
	}

	refs, err = store.ReferencedClipIDs(ctx, []string{"clip-shared"}, map[string]bool{ids1.alarmID: true, ids2.alarmID: true})
	if err != nil {
		t.Fatalf("ReferencedClipIDs full exclude: %v", err)
	}
	if refs["clip-shared"] {
		t.Fatal("expected clip-shared to have no remaining references")
	}

	deleted, err := store.DeleteAlarmsByIDs(ctx, []string{ids1.alarmID, ids1.alarmID, "missing"})
	if err != nil {
		t.Fatalf("DeleteAlarmsByIDs: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}

	// Only ids1.alarmID is gone; ids2.alarmID and captures/recognitions stay intact.
	assertRecordRows(t, store, ids1, true, false, true)
	assertRecordRows(t, store, ids2, true, true, true)
}

func TestStoreReferencedClipIDsProtectsRecognitionClips(t *testing.T) {
	store, dbStore, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	ids := seedRecordRows(t, store, "cam_01", time.Now().UTC())
	if err := dbStore.DB().Exec(
		`INSERT INTO event_clips (id, camera_id, path, status, started_at) VALUES (?, ?, ?, 'completed', ?)`,
		"clip-rec-only", "cam_01", "recordings/cam_01/2026-11-04/evt-clip-rec-only.mp4", time.Now().UTC(),
	).Error; err != nil {
		t.Fatalf("insert clip: %v", err)
	}
	if err := dbStore.DB().Exec(
		`UPDATE recognitions SET clip_id = ? WHERE id = ?`,
		"clip-rec-only", ids.recID,
	).Error; err != nil {
		t.Fatalf("link recognition to clip: %v", err)
	}

	refs, err := store.ReferencedClipIDs(ctx, []string{"clip-rec-only"}, map[string]bool{ids.alarmID: true})
	if err != nil {
		t.Fatalf("ReferencedClipIDs: %v", err)
	}
	if !refs["clip-rec-only"] {
		t.Fatal("expected clip referenced by recognition to remain protected even when alarms are excluded")
	}
}

func TestStoreEmergencyAlarmHelpersBatchingAndEmptyClipIDs(t *testing.T) {
	store, dbStore, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	const total = 205
	alarmIDs := make([]string, 0, total)
	clipIDs := make([]string, 0, total)
	now := time.Now().UTC()

	for i := 0; i < total; i++ {
		ids := seedRecordRows(t, store, "cam_01", now.Add(-time.Duration(i)*time.Minute))
		alarmIDs = append(alarmIDs, ids.alarmID)
		if i == 0 {
			// Leave clip_id NULL on the first row.
			continue
		}
		clipID := ids.alarmID + "-clip"
		clipIDs = append(clipIDs, clipID)
		if err := dbStore.DB().Exec(
			`INSERT INTO event_clips (id, camera_id, path, status, started_at) VALUES (?, ?, ?, 'completed', ?)`,
			clipID, "cam_01", "recordings/cam-01/2026-11-04/evt-"+clipID+".mp4", now,
		).Error; err != nil {
			t.Fatalf("insert clip %d: %v", i, err)
		}
		if err := dbStore.DB().Exec(
			`UPDATE alarms SET clip_id = ? WHERE id = ?`,
			clipID, ids.alarmID,
		).Error; err != nil {
			t.Fatalf("link alarm %d: %v", i, err)
		}
	}

	clipMap, err := store.AlarmClipIDs(ctx, alarmIDs)
	if err != nil {
		t.Fatalf("AlarmClipIDs batched: %v", err)
	}
	if len(clipMap) != total-1 {
		t.Fatalf("len(clipMap) = %d, want %d (NULL clip_id must be omitted)", len(clipMap), total-1)
	}

	excluded := map[string]bool{}
	for _, id := range alarmIDs {
		excluded[id] = true
	}
	refs, err := store.ReferencedClipIDs(ctx, clipIDs, excluded)
	if err != nil {
		t.Fatalf("ReferencedClipIDs batched: %v", err)
	}
	if len(refs) != 0 {
		t.Fatalf("expected no referenced clips when all alarms excluded, got %d", len(refs))
	}

	deleted, err := store.DeleteAlarmsByIDs(ctx, alarmIDs)
	if err != nil {
		t.Fatalf("DeleteAlarmsByIDs batched: %v", err)
	}
	if deleted != total {
		t.Fatalf("deleted = %d, want %d", deleted, total)
	}
}
