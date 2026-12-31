package spatial

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/spatial/internal/sqlcgen"
)

// ErrMapNotFound reports an absent canvas map as a domain condition, so the
// service does not have to import the ORM just to classify an error.
var ErrMapNotFound = errors.New("spatial: canvas map not found")

// RawDetectionPoint represents one perception event retrieved from captures or recognitions.
type RawDetectionPoint struct {
	CapturedAt time.Time `gorm:"column:captured_at"`
	CameraID   string    `gorm:"column:camera_id"`
	CropPath   string    `gorm:"column:crop_path"`
	ImagePath  string    `gorm:"column:image_path"`
	Details    string    `gorm:"column:details"`
	Score      float64   `gorm:"column:score"`
}

// TrajectoryFilter groups the constraints both trajectory queries share, so no
// caller can forget the empty-camera guard or the inclusive time window.
type TrajectoryFilter struct {
	// CameraIDs scopes the query to the cameras calibrated on the map.
	CameraIDs []string
	// MatchKey is the plate substring for vehicles and the person ID for persons.
	MatchKey string
	Start    time.Time
	End      time.Time
}

// Store encapsulates SQLite database operations for spatial maps and positions.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, database.ErrClosed
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, database.ErrClosed
	}
	return db, nil
}

// ListMaps returns all canvas maps ordered by creation time ascending.
func (s *Store) ListMaps(ctx context.Context) ([]CanvasMap, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListCanvasMaps(ctx)
	if err != nil {
		return nil, err
	}
	maps := make([]CanvasMap, len(rows))
	for i, row := range rows {
		maps[i] = mapCanvasMap(row)
	}
	return maps, nil
}

// GetMap returns a canvas map by ID. A missing row is reported as ErrMapNotFound.
func (s *Store) GetMap(ctx context.Context, id string) (*CanvasMap, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetCanvasMapByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMapNotFound
	}
	if err != nil {
		return nil, err
	}
	m := mapCanvasMap(row)
	return &m, nil
}

// CreateMap inserts a new canvas map record.
func (s *Store) CreateMap(ctx context.Context, m *CanvasMap) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if m.StorageBackend == "" {
		m.StorageBackend = "local"
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = now
	}
	return sqlcgen.New(db).CreateCanvasMap(ctx, sqlcgen.CreateCanvasMapParams{
		ID:             m.ID,
		Name:           m.Name,
		ImagePath:      m.ImagePath,
		Width:          int64(m.Width),
		Height:         int64(m.Height),
		CreatedAt:      m.CreatedAt.UTC(),
		UpdatedAt:      m.UpdatedAt.UTC(),
		StorageBackend: m.StorageBackend,
	})
}

// UpdateMapName updates the name of an existing canvas map.
func (s *Store) UpdateMapName(ctx context.Context, id, name string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return sqlcgen.New(db).UpdateCanvasMapName(ctx, sqlcgen.UpdateCanvasMapNameParams{
		Name:      name,
		UpdatedAt: time.Now().UTC(),
		ID:        id,
	})
}

// DeleteMap deletes a canvas map. Database cascades will clean up camera_canvas_positions.
func (s *Store) DeleteMap(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return sqlcgen.New(db).DeleteCanvasMap(ctx, id)
}

// GetPositionsByMap returns all calibrated camera positions for a map with joined camera names.
//
// Order is by camera name, not created_at: BatchSavePositions replaces the whole
// set on every save, so created_at is identical for all rows of a map and cannot
// express a stable order.
func (s *Store) GetPositionsByMap(ctx context.Context, mapID string) ([]CameraPositionInfo, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListCameraPositionsByMap(ctx, mapID)
	if err != nil {
		return nil, err
	}
	positions := make([]CameraPositionInfo, len(rows))
	for i, row := range rows {
		positions[i] = CameraPositionInfo{
			CameraID:   row.CameraID,
			CameraName: row.CameraName,
			X:          row.X,
			Y:          row.Y,
			Angle:      row.Angle,
		}
	}
	return positions, nil
}

// BatchSavePositions replaces all camera positions for a given map in a single transaction.
func (s *Store) BatchSavePositions(ctx context.Context, mapID string, positions []CameraCanvasPosition) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.DeleteCameraPositionsByMap(ctx, mapID); err != nil {
			return err
		}
		if len(positions) == 0 {
			return nil
		}
		now := time.Now().UTC()
		for i := range positions {
			p := &positions[i]
			if p.CreatedAt.IsZero() {
				p.CreatedAt = now
			}
			if p.UpdatedAt.IsZero() {
				p.UpdatedAt = now
			}
			if err := q.CreateCameraPosition(ctx, sqlcgen.CreateCameraPositionParams{
				CameraID:  p.CameraID,
				MapID:     p.MapID,
				X:         p.X,
				Y:         p.Y,
				Angle:     p.Angle,
				CreatedAt: p.CreatedAt.UTC(),
				UpdatedAt: p.UpdatedAt.UTC(),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListLocalMaps returns canvas maps whose image files are still marked as local.
func (s *Store) ListLocalMaps(ctx context.Context) ([]CanvasMap, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListLocalCanvasMaps(ctx)
	if err != nil {
		return nil, err
	}
	maps := make([]CanvasMap, len(rows))
	for i, row := range rows {
		maps[i] = CanvasMap{
			ID:        row.ID,
			ImagePath: row.ImagePath,
		}
	}
	return maps, nil
}

// MarkMapMigrated transitions a local canvas map row to the remote backend.
func (s *Store) MarkMapMigrated(ctx context.Context, id, backend string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return sqlcgen.New(db).MarkCanvasMapMigrated(ctx, sqlcgen.MarkCanvasMapMigratedParams{
		StorageBackend: backend,
		UpdatedAt:      time.Now().UTC(),
		ID:             id,
	})
}

func mapCanvasMap(row sqlcgen.CanvasMap) CanvasMap {
	return CanvasMap{
		ID:             row.ID,
		Name:           row.Name,
		ImagePath:      row.ImagePath,
		StorageBackend: row.StorageBackend,
		Width:          int(row.Width),
		Height:         int(row.Height),
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
}
