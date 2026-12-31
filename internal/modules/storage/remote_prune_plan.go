package storage

import (
	"context"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

const remotePruneQueryLimit = 500

// RemoteClipRow is the minimal projection required to plan remote clip cleanup.
type RemoteClipRow struct {
	ID        string
	Path      string
	SizeBytes int64
	StartedAt time.Time
}

// RemoteSnapshotSource supplies expired remote snapshot prune units from owning stores.
type RemoteSnapshotSource interface {
	ListExpiredSnapshotUnits(
		ctx context.Context,
		backend string,
		before time.Time,
		limit int,
	) ([]RemotePruneUnit, error)
}

// RemoteClipSource supplies uploaded remote clip rows and their total stored size.
type RemoteClipSource interface {
	ListUploadedClipsAfter(
		ctx context.Context,
		backend string,
		before *time.Time,
		afterStartedAt *time.Time,
		afterID string,
		limit int,
	) ([]RemoteClipRow, error)
	SumUploadedClipBytes(ctx context.Context, backend string) (int64, error)
}

// ClipReferenceChecker reports clip IDs still referenced by retained alarms/events.
type ClipReferenceChecker interface {
	ReferencedClipIDs(ctx context.Context, ids []string) (map[string]bool, error)
}

// RemotePrunePlanDeps wires narrow store sources into NewRemotePruneProvider.
type RemotePrunePlanDeps struct {
	Snapshots RemoteSnapshotSource
	Clips     RemoteClipSource
	ClipRefs  ClipReferenceChecker
	Limit     int
}

type remotePrunePlanProvider struct {
	snapshots RemoteSnapshotSource
	clips     RemoteClipSource
	clipRefs  ClipReferenceChecker
	limit     int
}

// NewRemotePruneProvider builds a RemotePruneProvider that derives retention-expired
// and over-quota remote cleanup plans from narrow SQLite-backed sources without bucket listing.
func NewRemotePruneProvider(deps RemotePrunePlanDeps) RemotePruneProvider {
	limit := deps.Limit
	if limit <= 0 {
		limit = remotePruneQueryLimit
	}
	return &remotePrunePlanProvider{
		snapshots: deps.Snapshots,
		clips:     deps.Clips,
		clipRefs:  deps.ClipRefs,
		limit:     limit,
	}
}

func (p *remotePrunePlanProvider) BuildRemotePrunePlan(
	ctx context.Context,
	cfg *StorageConfig,
	now time.Time,
) (RemotePrunePlan, error) {
	var plan RemotePrunePlan
	if p == nil || cfg == nil {
		return plan, nil
	}

	snapCutoff := now.AddDate(0, 0, -max(cfg.SnapshotsRetentionDays, 1))
	recCutoff := now.AddDate(0, 0, -max(cfg.RecordingsRetentionDays, 1))

	if p.snapshots != nil {
		expiredSnaps, err := p.snapshots.ListExpiredSnapshotUnits(ctx, BackendS3, snapCutoff, p.limit)
		if err != nil {
			return plan, err
		}
		plan.Expired = append(plan.Expired, expiredSnaps...)
	}

	expiredClips, err := p.queryUploadedClips(ctx, &recCutoff)
	if err != nil {
		return plan, err
	}
	plan.Expired = append(plan.Expired, expiredClips...)

	if p.clips != nil && cfg.S3 != nil && cfg.S3.QuotaGB > 0 {
		quotaBytes := cfg.S3.QuotaGB * 1024 * 1024 * 1024
		totalBytes, sumErr := p.clips.SumUploadedClipBytes(ctx, BackendS3)
		if sumErr != nil {
			return plan, sumErr
		}
		if totalBytes > quotaBytes {
			plan.ExcessBytes = totalBytes - quotaBytes
			quotaClips, err := p.queryUploadedClips(ctx, nil)
			if err != nil {
				return plan, err
			}
			plan.QuotaExcess = append(plan.QuotaExcess, quotaClips...)
		}
	}

	return plan, nil
}

func (p *remotePrunePlanProvider) queryUploadedClips(
	ctx context.Context,
	before *time.Time,
) ([]RemotePruneUnit, error) {
	if p.clips == nil {
		return nil, nil
	}
	units := make([]RemotePruneUnit, 0)
	var afterStartedAt *time.Time
	afterID := ""
	for len(units) < p.limit {
		rows, err := p.clips.ListUploadedClipsAfter(
			ctx,
			BackendS3,
			before,
			afterStartedAt,
			afterID,
			p.limit,
		)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		var protected map[string]bool
		if p.clipRefs != nil {
			protected, err = p.clipRefs.ReferencedClipIDs(ctx, ids)
			if err != nil {
				return nil, err
			}
		}
		for _, r := range rows {
			if protected[r.ID] {
				continue
			}
			keys := filestore.NormalizeObjectKeys(filestore.NamespaceRecordings, r.Path)
			if len(keys) == 0 {
				continue
			}
			units = append(units, RemotePruneUnit{
				ID:        "clip:" + r.ID,
				ClipID:    r.ID,
				Keys:      keys,
				SizeBytes: max(r.SizeBytes, int64(0)),
				CreatedAt: r.StartedAt,
			})
			if len(units) >= p.limit {
				break
			}
		}
		if len(rows) < p.limit {
			break
		}
		last := rows[len(rows)-1].StartedAt
		afterStartedAt = &last
		afterID = rows[len(rows)-1].ID
	}
	return units, nil
}
