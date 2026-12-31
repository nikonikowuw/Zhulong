package eventclip

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
)

func TestStoreReconcileDeletedClips(t *testing.T) {
	ctx := context.Background()
	var nilStore *Store
	if n, err := nilStore.ReconcileDeletedClips(ctx, []string{"x"}); err != nil || n != 0 {
		t.Fatalf("nil store ReconcileDeletedClips = (%d, %v), want (0, nil)", n, err)
	}

	dbStore := database.New(t.TempDir(), zap.NewNop())
	if err := dbStore.OpenAndMigrate(ctx); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	t.Cleanup(func() {
		if err := dbStore.Close(); err != nil {
			t.Logf("close db: %v", err)
		}
	})

	db := dbStore.SQLDB()
	if _, err := db.Exec(`INSERT INTO cameras (id, name, enabled) VALUES ('cam-r', 'Cam', 1)`); err != nil {
		t.Fatalf("seed camera: %v", err)
	}
	now := time.Now().UTC()
	const totalCompleted = 205
	ids := make([]string, 0, totalCompleted+3)
	for i := range totalCompleted {
		id := fmt.Sprintf("clip-%03d", i)
		if _, err := db.Exec(
			`INSERT INTO event_clips (id, camera_id, path, status, started_at, storage_backend, upload_status)
			 VALUES (?, 'cam-r', ?, 'completed', ?, 's3', 'uploaded')`,
			id, "recordings/"+id+".mp4", now,
		); err != nil {
			t.Fatalf("seed clip %s: %v", id, err)
		}
		ids = append(ids, id)
	}
	// Duplicates and empty IDs must be ignored; active recording rows must survive.
	if _, err := db.Exec(
		`INSERT INTO event_clips (id, camera_id, path, status, started_at, storage_backend, upload_status)
		 VALUES ('clip-active', 'cam-r', 'recordings/active.mp4', 'recording', ?, 'local', 'local')`,
		now,
	); err != nil {
		t.Fatalf("seed active clip: %v", err)
	}
	ids = append(ids, "", "clip-000", "clip-active")

	store := NewStore(dbStore)
	deleted, err := store.ReconcileDeletedClips(ctx, ids)
	if err != nil {
		t.Fatalf("ReconcileDeletedClips: %v", err)
	}
	if deleted != totalCompleted {
		t.Fatalf("deleted = %d, want %d", deleted, totalCompleted)
	}

	var activeCount int64
	if err := db.QueryRow("SELECT COUNT(*) FROM event_clips WHERE id = 'clip-active'").Scan(&activeCount); err != nil {
		t.Fatalf("count active clip: %v", err)
	}
	if activeCount != 1 {
		t.Fatalf("active recording clip must not be deleted, count=%d", activeCount)
	}
}
