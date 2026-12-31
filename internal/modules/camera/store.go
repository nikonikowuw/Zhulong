package camera

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera/internal/sqlcgen"
)

var (
	ErrCameraNotFound   = errors.New("camera not found")
	ErrRevisionConflict = errors.New("camera revision conflict")
	ErrDuplicateCamera  = errors.New("camera already exists")
)

// UpdateCameraParams bundles parameters for conditional camera updates.
type UpdateCameraParams struct {
	Name             *string
	Enabled          *bool
	ID               string
	Streams          []CameraStream
	UpdateStreams    bool
	ExpectedRevision int64
}

// CameraStore defines database persistence operations for cameras and their streams.
type CameraStore interface {
	Create(ctx context.Context, camera *Camera, streams []CameraStream) error
	GetByID(ctx context.Context, id string) (*Camera, error)
	List(ctx context.Context, limit, offset int) ([]Camera, int64, error)
	Update(ctx context.Context, params UpdateCameraParams) (*Camera, error)
	Delete(ctx context.Context, id string) error
	HasAnyEncryptedStreams(ctx context.Context) (bool, error)
	FindMissingIDs(ctx context.Context, cameraIDs []string) ([]string, error)
}

type sqlcCameraStore struct {
	dbProvider database.SQLProvider
}

// NewCameraStore constructs a CameraStore backed by sqlc and database/sql.
func NewCameraStore(dbProvider database.SQLProvider) CameraStore {
	return &sqlcCameraStore{dbProvider: dbProvider}
}

func (s *sqlcCameraStore) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db, nil
}

func (s *sqlcCameraStore) Create(
	ctx context.Context,
	camera *Camera,
	streams []CameraStream,
) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		existingCount, err := q.CountCamerasByID(ctx, camera.ID)
		if err != nil {
			return fmt.Errorf("check existing camera: %w", err)
		}
		if existingCount > 0 {
			return ErrDuplicateCamera
		}

		now := time.Now().UTC()
		camera.CreatedAt = now
		camera.UpdatedAt = now
		if camera.Revision <= 0 {
			camera.Revision = 1
		}

		if err := q.CreateCamera(ctx, sqlcgen.CreateCameraParams{
			ID:        camera.ID,
			Name:      camera.Name,
			Enabled:   camera.Enabled,
			Revision:  camera.Revision,
			CreatedAt: camera.CreatedAt,
			UpdatedAt: camera.UpdatedAt,
		}); err != nil {
			return fmt.Errorf("create camera record: %w", err)
		}

		if err := insertCameraStreams(ctx, q, camera.ID, streams, now); err != nil {
			return fmt.Errorf("create camera streams: %w", err)
		}
		camera.Streams = streams
		return nil
	})
}

func (s *sqlcCameraStore) GetByID(ctx context.Context, id string) (*Camera, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	q := sqlcgen.New(db)
	row, err := q.GetCameraByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCameraNotFound
		}
		return nil, fmt.Errorf("get camera by id: %w", err)
	}
	streamRows, err := q.ListCameraStreamsByCameraID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get camera streams: %w", err)
	}
	camera := mapCamera(row)
	camera.Streams = mapCameraStreams(streamRows)
	return &camera, nil
}

func (s *sqlcCameraStore) List(ctx context.Context, limit, offset int) ([]Camera, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}

	q := sqlcgen.New(db)
	total, err := q.CountCameras(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count cameras: %w", err)
	}

	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	rows, err := q.ListCameras(ctx, sqlcgen.ListCamerasParams{
		Limit:  int64(limit),
		Offset: int64(offset),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("list cameras: %w", err)
	}
	if len(rows) == 0 {
		return []Camera{}, total, nil
	}

	cameraIDs := make([]string, len(rows))
	cameras := make([]Camera, len(rows))
	for i, row := range rows {
		cameras[i] = mapCamera(row)
		cameraIDs[i] = row.ID
	}

	streamRows, err := q.ListCameraStreamsByCameraIDs(ctx, cameraIDs)
	if err != nil {
		return nil, 0, fmt.Errorf("list camera streams: %w", err)
	}
	streamsByCamera := make(map[string][]CameraStream, len(rows))
	for _, sRow := range streamRows {
		streamsByCamera[sRow.CameraID] = append(streamsByCamera[sRow.CameraID], mapCameraStream(sRow))
	}
	for i := range cameras {
		cameras[i].Streams = streamsByCamera[cameras[i].ID]
	}

	return cameras, total, nil
}

func (s *sqlcCameraStore) Update(ctx context.Context, params UpdateCameraParams) (*Camera, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	var updatedCamera Camera
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		current, err := q.GetCameraByID(ctx, params.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrCameraNotFound
			}
			return fmt.Errorf("find camera for update: %w", err)
		}

		if current.Revision != params.ExpectedRevision {
			return ErrRevisionConflict
		}

		name := current.Name
		if params.Name != nil {
			name = *params.Name
		}
		enabled := current.Enabled
		if params.Enabled != nil {
			enabled = *params.Enabled
		}

		now := time.Now().UTC()
		affected, err := q.UpdateCameraWithRevision(ctx, sqlcgen.UpdateCameraWithRevisionParams{
			Name:       name,
			Enabled:    enabled,
			Revision:   current.Revision + 1,
			UpdatedAt:  now,
			ID:         params.ID,
			Revision_2: params.ExpectedRevision,
		})
		if err != nil {
			return fmt.Errorf("update camera: %w", err)
		}
		if affected == 0 {
			return ErrRevisionConflict
		}

		if params.UpdateStreams {
			if err := q.DeleteCameraStreamsByCameraID(ctx, params.ID); err != nil {
				return fmt.Errorf("delete old camera streams: %w", err)
			}
			if err := insertCameraStreams(ctx, q, params.ID, params.Streams, now); err != nil {
				return fmt.Errorf("insert updated camera streams: %w", err)
			}
		}

		row, err := q.GetCameraByID(ctx, params.ID)
		if err != nil {
			return err
		}
		streamRows, err := q.ListCameraStreamsByCameraID(ctx, params.ID)
		if err != nil {
			return err
		}
		updatedCamera = mapCamera(row)
		updatedCamera.Streams = mapCameraStreams(streamRows)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updatedCamera, nil
}

func (s *sqlcCameraStore) Delete(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		count, err := q.CountCamerasByID(ctx, id)
		if err != nil {
			return fmt.Errorf("check camera existence: %w", err)
		}
		if count == 0 {
			return ErrCameraNotFound
		}

		if err := q.DeleteCameraStreamsByCameraID(ctx, id); err != nil {
			return fmt.Errorf("delete camera streams: %w", err)
		}
		if err := q.DeleteCameraByID(ctx, id); err != nil {
			return fmt.Errorf("delete camera: %w", err)
		}
		return nil
	})
}

func (s *sqlcCameraStore) HasAnyEncryptedStreams(ctx context.Context) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}

	count, err := sqlcgen.New(db).CountEncryptedCameraStreams(ctx)
	if err != nil {
		return false, fmt.Errorf("count encrypted streams: %w", err)
	}
	return count > 0, nil
}

// FindMissingIDs returns the subset of cameraIDs that have no matching camera row.
func (s *sqlcCameraStore) FindMissingIDs(ctx context.Context, cameraIDs []string) ([]string, error) {
	if len(cameraIDs) == 0 {
		return []string{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	found, err := sqlcgen.New(db).FindExistingCameraIDs(ctx, cameraIDs)
	if err != nil {
		return nil, fmt.Errorf("lookup camera ids: %w", err)
	}
	existing := make(map[string]struct{}, len(found))
	for _, id := range found {
		existing[id] = struct{}{}
	}
	missing := make([]string, 0, len(cameraIDs))
	for _, id := range cameraIDs {
		if _, ok := existing[id]; !ok {
			missing = append(missing, id)
		}
	}
	slices.Sort(missing)
	return missing, nil
}

func insertCameraStreams(
	ctx context.Context,
	q *sqlcgen.Queries,
	cameraID string,
	streams []CameraStream,
	now time.Time,
) error {
	for i := range streams {
		s := &streams[i]
		s.CameraID = cameraID
		s.CreatedAt = now
		s.UpdatedAt = now
		if s.Protocol == "" {
			s.Protocol = ProtocolRTSP
		}
		if s.Transport == "" {
			s.Transport = TransportTCP
		}
		if s.FPSDenominator == 0 {
			s.FPSDenominator = 1
		}
		id, err := q.CreateCameraStream(ctx, sqlcgen.CreateCameraStreamParams{
			CameraID:       s.CameraID,
			Role:           s.Role,
			Protocol:       s.Protocol,
			EncryptedUri:   s.EncryptedURI,
			Transport:      s.Transport,
			Codec:          s.Codec,
			Width:          int64(s.Width),
			Height:         int64(s.Height),
			FpsNumerator:   int64(s.FPSNumerator),
			FpsDenominator: int64(s.FPSDenominator),
			CreatedAt:      s.CreatedAt,
			UpdatedAt:      s.UpdatedAt,
		})
		if err != nil {
			return err
		}
		s.ID = id
	}
	return nil
}

func mapCamera(row sqlcgen.Camera) Camera {
	return Camera{
		ID:        row.ID,
		Name:      row.Name,
		Enabled:   row.Enabled,
		Revision:  row.Revision,
		CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
	}
}

func mapCameraStream(row sqlcgen.CameraStream) CameraStream {
	return CameraStream{
		ID:             row.ID,
		CameraID:       row.CameraID,
		Role:           row.Role,
		Protocol:       row.Protocol,
		EncryptedURI:   row.EncryptedUri,
		Transport:      row.Transport,
		Codec:          row.Codec,
		Width:          int(row.Width),
		Height:         int(row.Height),
		FPSNumerator:   int(row.FpsNumerator),
		FPSDenominator: int(row.FpsDenominator),
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
}

func mapCameraStreams(rows []sqlcgen.CameraStream) []CameraStream {
	out := make([]CameraStream, len(rows))
	for i, row := range rows {
		out[i] = mapCameraStream(row)
	}
	return out
}
