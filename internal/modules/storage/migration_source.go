package storage

import (
	"context"
	"fmt"
)

// MigrationAssetStore streams unmigrated local assets for one domain's tables and
// commits backend transitions once their remote object keys are verified.
type MigrationAssetStore interface {
	Tables() []string
	CountLocalAssets(ctx context.Context) (int, error)
	WalkLocalAssets(ctx context.Context, batchSize int, fn func([]MigrationAsset) error) error
	MarkAssetMigrated(ctx context.Context, asset MigrationAsset, backend string) error
}

type compositeMigrationSource struct {
	namespaceRoots map[string]string
	stores         []MigrationAssetStore
	byTable        map[string]MigrationAssetStore
}

// NewCompositeMigrationSource composes per-domain MigrationAssetStore adapters into
// one MigrationSource, routing MarkAssetMigrated by asset table name.
func NewCompositeMigrationSource(
	namespaceRoots map[string]string,
	stores ...MigrationAssetStore,
) MigrationSource {
	copied := make(map[string]string, len(namespaceRoots))
	for k, v := range namespaceRoots {
		copied[k] = v
	}
	filtered := make([]MigrationAssetStore, 0, len(stores))
	byTable := make(map[string]MigrationAssetStore)
	for _, s := range stores {
		if s == nil {
			continue
		}
		filtered = append(filtered, s)
		for _, tbl := range s.Tables() {
			byTable[tbl] = s
		}
	}
	return &compositeMigrationSource{
		namespaceRoots: copied,
		stores:         filtered,
		byTable:        byTable,
	}
}

func (s *compositeMigrationSource) NamespaceRoots() map[string]string {
	out := make(map[string]string, len(s.namespaceRoots))
	for k, v := range s.namespaceRoots {
		out[k] = v
	}
	return out
}

func (s *compositeMigrationSource) CountLocalAssets(ctx context.Context) (int, error) {
	total := 0
	for _, store := range s.stores {
		n, err := store.CountLocalAssets(ctx)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func (s *compositeMigrationSource) WalkLocalAssets(
	ctx context.Context,
	batchSize int,
	fn func([]MigrationAsset) error,
) error {
	if batchSize <= 0 {
		batchSize = defaultMigrationBatchSize
	}
	for _, store := range s.stores {
		if err := store.WalkLocalAssets(ctx, batchSize, fn); err != nil {
			return err
		}
	}
	return nil
}

func (s *compositeMigrationSource) MarkAssetMigrated(ctx context.Context, asset MigrationAsset) error {
	store, ok := s.byTable[asset.Table]
	if !ok {
		return fmt.Errorf("unsupported migration table %q", asset.Table)
	}
	return store.MarkAssetMigrated(ctx, asset, BackendS3)
}
