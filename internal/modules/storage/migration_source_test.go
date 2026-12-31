package storage

import (
	"context"
	"strings"
	"testing"
)

type stubMigrationAssetStore struct {
	tables []string
	assets []MigrationAsset
	marked []string
}

func (s *stubMigrationAssetStore) Tables() []string { return s.tables }

func (s *stubMigrationAssetStore) CountLocalAssets(context.Context) (int, error) {
	return len(s.assets), nil
}

func (s *stubMigrationAssetStore) WalkLocalAssets(
	_ context.Context,
	_ int,
	fn func([]MigrationAsset) error,
) error {
	if len(s.assets) == 0 {
		return nil
	}
	return fn(s.assets)
}

func (s *stubMigrationAssetStore) MarkAssetMigrated(_ context.Context, asset MigrationAsset, backend string) error {
	s.marked = append(s.marked, asset.Table+":"+asset.ID+":"+backend)
	return nil
}

func TestCompositeMigrationSource_RoutesAndIsolatesRoots(t *testing.T) {
	roots := map[string]string{"faces": "/data/faces"}
	s1 := &stubMigrationAssetStore{
		tables: []string{"recognitions", "alarms"},
		assets: []MigrationAsset{{Table: "recognitions", ID: "r1"}},
	}
	s2 := &stubMigrationAssetStore{
		tables: []string{"event_clips"},
		assets: []MigrationAsset{{Table: "event_clips", ID: "c1", IsClip: true}},
	}

	src := NewCompositeMigrationSource(roots, nil, s1, s2)
	roots["faces"] = "/mutated"
	if got := src.NamespaceRoots()["faces"]; got != "/data/faces" {
		t.Fatalf("NamespaceRoots leaked mutable map: got %q", got)
	}

	total, err := src.CountLocalAssets(context.Background())
	if err != nil {
		t.Fatalf("CountLocalAssets: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected count 2, got %d", total)
	}
	var assets []MigrationAsset
	if err := src.WalkLocalAssets(context.Background(), 10, func(batch []MigrationAsset) error {
		assets = append(assets, batch...)
		return nil
	}); err != nil {
		t.Fatalf("WalkLocalAssets: %v", err)
	}
	if len(assets) != 2 {
		t.Fatalf("expected 2 assets, got %+v", assets)
	}

	for _, asset := range assets {
		if err := src.MarkAssetMigrated(context.Background(), asset); err != nil {
			t.Fatalf("MarkAssetMigrated(%+v): %v", asset, err)
		}
	}
	if len(s1.marked) != 1 || s1.marked[0] != "recognitions:r1:s3" {
		t.Fatalf("unexpected s1 marks: %v", s1.marked)
	}
	if len(s2.marked) != 1 || s2.marked[0] != "event_clips:c1:s3" {
		t.Fatalf("unexpected s2 marks: %v", s2.marked)
	}

	err = src.MarkAssetMigrated(context.Background(), MigrationAsset{Table: "unknown", ID: "x"})
	if err == nil || !strings.Contains(err.Error(), "unsupported migration table") {
		t.Fatalf("expected unsupported migration table error, got %v", err)
	}
}
