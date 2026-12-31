package algorithm

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/algo/catalog/internal/sqlcgen"
)

var _ algorunner.LifecycleStore = (*Store)(nil)

var (
	ErrNotFound = errors.New("record not found")

	// 包内哨兵：都是装配顺序或调用方式错误，调用方只需向上传播。
	errNilAlgorithm     = errors.New("algorithm is nil")
	errNoDBProvider     = errors.New("database provider is nil")
	errDatabaseNotReady = errors.New("database is not ready")
)

// Store handles database persistence for algorithms, analysis tasks, and face galleries.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errNoDBProvider
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errDatabaseNotReady
	}
	return db, nil
}

// --- Algorithm Operations ---

func (s *Store) CreateAlgorithm(ctx context.Context, algo *Algorithm) error {
	if algo == nil {
		return errNilAlgorithm
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if algo.CreatedAt.IsZero() {
		algo.CreatedAt = now
	} else {
		algo.CreatedAt = algo.CreatedAt.UTC()
	}
	if algo.UpdatedAt.IsZero() {
		algo.UpdatedAt = now
	} else {
		algo.UpdatedAt = algo.UpdatedAt.UTC()
	}
	if algo.ManifestJSON == "" {
		algo.ManifestJSON = "{}"
	}
	if algo.ConfigSchemaJSON == "" {
		algo.ConfigSchemaJSON = "{}"
	}
	if algo.Status == "" {
		algo.Status = StatusDisabled
	}
	return sqlcgen.New(db).CreateAlgorithm(ctx, sqlcgen.CreateAlgorithmParams{
		ID:                 algo.ID,
		Name:               algo.Name,
		Version:            algo.Version,
		TaskType:           algo.TaskType,
		Category:           algo.Category,
		TargetArch:         algo.TargetArch,
		TargetDevice:       algo.TargetDevice,
		ComputeCost:        int64(algo.ComputeCost),
		MemoryMb:           int64(algo.MemoryMB),
		Description:        algo.Description,
		ManifestJson:       algo.ManifestJSON,
		ConfigSchemaJson:   algo.ConfigSchemaJSON,
		Status:             algo.Status,
		PreviousVersion:    algo.PreviousVersion,
		SupportsMotionGate: algo.SupportsMotionGate,
		CreatedAt:          algo.CreatedAt,
		UpdatedAt:          algo.UpdatedAt,
	})
}

func (s *Store) GetAlgorithm(ctx context.Context, id string) (*Algorithm, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetAlgorithmByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	algo := mapAlgorithm(row)
	return &algo, nil
}

// GetAlgorithmPackage implements algorunner.LifecycleStore.
func (s *Store) GetAlgorithmPackage(ctx context.Context, id string) (algorunner.PackageMeta, error) {
	algo, err := s.GetAlgorithm(ctx, id)
	if err != nil {
		return algorunner.PackageMeta{}, err
	}
	return algo.ToPackageMeta(), nil
}

func (s *Store) GetAlgorithmByName(ctx context.Context, name string) (*Algorithm, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetAlgorithmByName(ctx, name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	algo := mapAlgorithm(row)
	return &algo, nil
}

func (s *Store) ListAlgorithms(ctx context.Context) ([]Algorithm, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListAlgorithms(ctx)
	if err != nil {
		return nil, err
	}
	list := make([]Algorithm, len(rows))
	for i, row := range rows {
		list[i] = mapAlgorithm(row)
	}
	return list, nil
}

func (s *Store) UpdateAlgorithm(ctx context.Context, algo *Algorithm) error {
	if algo == nil {
		return errNilAlgorithm
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	algo.UpdatedAt = time.Now().UTC()
	return sqlcgen.New(db).UpdateAlgorithm(ctx, sqlcgen.UpdateAlgorithmParams{
		Name:               algo.Name,
		Version:            algo.Version,
		TaskType:           algo.TaskType,
		Category:           algo.Category,
		TargetArch:         algo.TargetArch,
		TargetDevice:       algo.TargetDevice,
		ComputeCost:        int64(algo.ComputeCost),
		MemoryMb:           int64(algo.MemoryMB),
		Description:        algo.Description,
		ManifestJson:       algo.ManifestJSON,
		ConfigSchemaJson:   algo.ConfigSchemaJSON,
		Status:             algo.Status,
		PreviousVersion:    algo.PreviousVersion,
		SupportsMotionGate: algo.SupportsMotionGate,
		CreatedAt:          algo.CreatedAt.UTC(),
		UpdatedAt:          algo.UpdatedAt,
		ID:                 algo.ID,
	})
}

func (s *Store) UpdateAlgorithmStatus(ctx context.Context, id, status string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	affected, err := sqlcgen.New(db).UpdateAlgorithmStatus(ctx, sqlcgen.UpdateAlgorithmStatusParams{
		Status:    status,
		UpdatedAt: time.Now().UTC(),
		ID:        id,
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// RollbackAlgorithmVersion rolls back the algorithm's active version in the database
// to targetVersion, preserves failedVersion in previous_version, and marks status as ACTIVE.
func (s *Store) RollbackAlgorithmVersion(ctx context.Context, id, targetVersion, failedVersion string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	affected, err := sqlcgen.New(db).RollbackAlgorithmVersion(ctx, sqlcgen.RollbackAlgorithmVersionParams{
		Version:         targetVersion,
		PreviousVersion: failedVersion,
		Status:          StatusActive,
		UpdatedAt:       time.Now().UTC(),
		ID:              id,
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteAlgorithm(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	affected, err := sqlcgen.New(db).DeleteAlgorithm(ctx, id)
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// AlgorithmSnapshot carries the immutable identity fields copied into perception records.
type AlgorithmSnapshot struct {
	ID      string
	Name    string
	Version string
}

// FindSnapshotsByIDs returns identity snapshots for any matching algorithm rows.
// Missing IDs are omitted rather than treated as an error.
func (s *Store) FindSnapshotsByIDs(ctx context.Context, ids []string) ([]AlgorithmSnapshot, error) {
	if len(ids) == 0 {
		return []AlgorithmSnapshot{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).FindAlgorithmSnapshotsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]AlgorithmSnapshot, len(rows))
	for i, row := range rows {
		out[i] = AlgorithmSnapshot{
			ID:      row.ID,
			Name:    row.Name,
			Version: row.Version,
		}
	}
	return out, nil
}

func mapAlgorithm(row sqlcgen.Algorithm) Algorithm {
	return Algorithm{
		ID:                 row.ID,
		Name:               row.Name,
		Version:            row.Version,
		TaskType:           row.TaskType,
		Category:           row.Category,
		TargetArch:         row.TargetArch,
		TargetDevice:       row.TargetDevice,
		ComputeCost:        int(row.ComputeCost),
		MemoryMB:           int(row.MemoryMb),
		Description:        row.Description,
		ManifestJSON:       row.ManifestJson,
		ConfigSchemaJSON:   row.ConfigSchemaJson,
		SupportsMotionGate: row.SupportsMotionGate,
		Status:             row.Status,
		PreviousVersion:    row.PreviousVersion,
		CreatedAt:          row.CreatedAt,
		UpdatedAt:          row.UpdatedAt,
	}
}
