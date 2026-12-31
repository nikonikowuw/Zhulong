package storage

import (
	"context"
	"testing"
	"time"
)

type stubRemoteSnapshotSource struct {
	units      []RemotePruneUnit
	gotBefore  time.Time
	gotBackend string
}

func (s *stubRemoteSnapshotSource) ListExpiredSnapshotUnits(
	_ context.Context,
	backend string,
	before time.Time,
	_ int,
) ([]RemotePruneUnit, error) {
	s.gotBackend = backend
	s.gotBefore = before
	return s.units, nil
}

type stubRemoteClipSource struct {
	all        []RemoteClipRow
	totalBytes int64
}

func (s *stubRemoteClipSource) ListUploadedClipsAfter(
	_ context.Context,
	_ string,
	before *time.Time,
	_ *time.Time,
	afterID string,
	limit int,
) ([]RemoteClipRow, error) {
	started := afterID == ""
	var out []RemoteClipRow
	for _, row := range s.all {
		if !started {
			if row.ID == afterID {
				started = true
			}
			continue
		}
		if before != nil && !row.StartedAt.Before(*before) {
			continue
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *stubRemoteClipSource) SumUploadedClipBytes(context.Context, string) (int64, error) {
	return s.totalBytes, nil
}

type stubClipRefChecker map[string]bool

func (s stubClipRefChecker) ReferencedClipIDs(_ context.Context, ids []string) (map[string]bool, error) {
	out := make(map[string]bool)
	for _, id := range ids {
		if s[id] {
			out[id] = true
		}
	}
	return out, nil
}

func TestRemotePruneProvider_BuildsPlanWithProtectionAndQuota(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	snaps := &stubRemoteSnapshotSource{
		units: []RemotePruneUnit{{ID: "rec:1", SnapshotID: "1", Keys: []string{"snapshots/1.jpg"}}},
	}
	clips := &stubRemoteClipSource{
		all: []RemoteClipRow{
			{ID: "clip-1", Path: "recordings/1.mp4", SizeBytes: 100, StartedAt: now.Add(-20 * 24 * time.Hour)},
			{ID: "clip-ref", Path: "recordings/ref.mp4", SizeBytes: 200, StartedAt: now.Add(-20 * 24 * time.Hour)},
			{ID: "clip-2", Path: "recordings/2.mp4", SizeBytes: 300, StartedAt: now.Add(-2 * time.Hour)},
		},
		totalBytes: 2 * 1024 * 1024 * 1024,
	}

	provider := NewRemotePruneProvider(RemotePrunePlanDeps{
		Snapshots: snaps,
		Clips:     clips,
		ClipRefs:  stubClipRefChecker{"clip-ref": true},
		Limit:     2,
	})
	cfg := DefaultStorageConfig()
	cfg.Backend = BackendS3
	cfg.SnapshotsRetentionDays = 7
	cfg.RecordingsRetentionDays = 10
	cfg.S3 = &S3Config{QuotaGB: 1}

	plan, err := provider.BuildRemotePrunePlan(context.Background(), &cfg, now)
	if err != nil {
		t.Fatalf("BuildRemotePrunePlan failed: %v", err)
	}
	if snaps.gotBackend != BackendS3 || !snaps.gotBefore.Equal(now.AddDate(0, 0, -7)) {
		t.Fatalf("unexpected snapshot query args: backend=%q before=%v", snaps.gotBackend, snaps.gotBefore)
	}
	if len(plan.Expired) != 2 || plan.Expired[0].ID != "rec:1" || plan.Expired[1].ID != "clip:clip-1" {
		t.Fatalf("unexpected expired units: %+v", plan.Expired)
	}
	if plan.ExcessBytes != 1*1024*1024*1024 {
		t.Fatalf("ExcessBytes = %d, want 1 GiB", plan.ExcessBytes)
	}
	if len(plan.QuotaExcess) != 2 || plan.QuotaExcess[0].ID != "clip:clip-1" || plan.QuotaExcess[1].ID != "clip:clip-2" {
		t.Fatalf("unexpected quota excess units: %+v", plan.QuotaExcess)
	}
}
