package spatial

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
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
	dbProvider database.DBProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.DBProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db(ctx context.Context) *gorm.DB {
	return s.dbProvider.DB().WithContext(ctx)
}

// ListMaps returns all canvas maps ordered by creation time ascending.
func (s *Store) ListMaps(ctx context.Context) ([]CanvasMap, error) {
	maps, err := gorm.G[CanvasMap](s.db(ctx)).Order("created_at ASC, id ASC").Find(ctx)
	if err != nil {
		return nil, err
	}
	if maps == nil {
		maps = []CanvasMap{}
	}
	return maps, nil
}

// GetMap returns a canvas map by ID. A missing row is reported as ErrMapNotFound.
func (s *Store) GetMap(ctx context.Context, id string) (*CanvasMap, error) {
	m, err := gorm.G[CanvasMap](s.db(ctx)).Where("id = ?", id).First(ctx)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrMapNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// CreateMap inserts a new canvas map record.
func (s *Store) CreateMap(ctx context.Context, m *CanvasMap) error {
	return gorm.G[CanvasMap](s.db(ctx)).Create(ctx, m)
}

// UpdateMapName updates the name of an existing canvas map.
func (s *Store) UpdateMapName(ctx context.Context, id, name string) error {
	_, err := gorm.G[CanvasMap](s.db(ctx)).Where("id = ?", id).Update(ctx, "name", name)
	return err
}

// DeleteMap deletes a canvas map. Database cascades will clean up camera_canvas_positions.
func (s *Store) DeleteMap(ctx context.Context, id string) error {
	_, err := gorm.G[CanvasMap](s.db(ctx)).Where("id = ?", id).Delete(ctx)
	return err
}

// GetPositionsByMap returns all calibrated camera positions for a map with joined camera names.
//
// Order is by camera name, not created_at: BatchSavePositions replaces the whole
// set on every save, so created_at is identical for all rows of a map and cannot
// express a stable order.
func (s *Store) GetPositionsByMap(ctx context.Context, mapID string) ([]CameraPositionInfo, error) {
	positions := []CameraPositionInfo{}
	err := s.db(ctx).Table("camera_canvas_positions AS p").
		Select("p.camera_id, COALESCE(c.name, '') AS camera_name, p.x, p.y, p.angle").
		Joins("LEFT JOIN cameras AS c ON c.id = p.camera_id").
		Where("p.map_id = ?", mapID).
		Order("COALESCE(c.name, '') ASC, p.camera_id ASC").
		Scan(&positions).Error
	if err != nil {
		return nil, err
	}
	return positions, nil
}

// BatchSavePositions replaces all camera positions for a given map in a single transaction.
func (s *Store) BatchSavePositions(ctx context.Context, mapID string, positions []CameraCanvasPosition) error {
	return s.db(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := gorm.G[CameraCanvasPosition](tx).Where("map_id = ?", mapID).Delete(ctx); err != nil {
			return err
		}
		if len(positions) == 0 {
			return nil
		}
		return gorm.G[CameraCanvasPosition](tx).CreateInBatches(ctx, &positions, len(positions))
	})
}

// ListLocalMaps returns canvas maps whose image files are still marked as local.
func (s *Store) ListLocalMaps(ctx context.Context) ([]CanvasMap, error) {
	rows := make([]CanvasMap, 0)
	if err := s.db(ctx).
		Select("id, image_path").
		Where("storage_backend = ?", "local").
		Order("created_at ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// MarkMapMigrated transitions a local canvas map row to the remote backend.
func (s *Store) MarkMapMigrated(ctx context.Context, id, backend string) error {
	return s.db(ctx).Model(&CanvasMap{}).
		Where("id = ? AND storage_backend = ?", id, "local").
		Update("storage_backend", backend).Error
}
