package asyncjob

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/asyncjob/internal/sqlcgen"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

var (
	// ErrNotFound reports that no job exists for the requested id.
	ErrNotFound = errors.New("async job not found")
	// ErrNotCancellable reports that the job already reached a terminal state.
	ErrNotCancellable = errors.New("async job is not in a cancellable state")
	// ErrNilJob reports a caller mistake instead of storing a partially formed row.
	ErrNilJob = errors.New("job is nil")
)

// Store handles SQLite persistence for system background jobs.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore constructs a new Store instance.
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

// CreateJob persists a newly submitted job.
func (s *Store) CreateJob(ctx context.Context, job *Job) error {
	if job == nil {
		return ErrNilJob
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = now
	}
	if job.MetadataJSON == "" {
		job.MetadataJSON = "{}"
	}
	return sqlcgen.New(db).CreateAsyncJob(ctx, sqlcgen.CreateAsyncJobParams{
		ID:           job.ID,
		Type:         job.Type,
		Status:       string(job.Status),
		Progress:     int64(job.Progress),
		Total:        int64(job.Total),
		Processed:    int64(job.Processed),
		Succeeded:    int64(job.Succeeded),
		Failed:       int64(job.Failed),
		CurrentStage: job.CurrentStage,
		CurrentFile:  job.CurrentFile,
		MetadataJson: job.MetadataJSON,
		ResultJson:   job.ResultJSON,
		ErrorMessage: job.ErrorMessage,
		CreatedAt:    job.CreatedAt.UTC(),
		UpdatedAt:    job.UpdatedAt.UTC(),
		FinishedAt:   toNullTime(job.FinishedAt),
		ErrorCode:    job.ErrorCode,
	})
}

// GetJob fetches a job by ID.
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetAsyncJobByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	job := mapJob(row)
	return &job, nil
}

// ListJobs returns jobs ordered by creation time descending.
//
// COUNT and the page read share one read transaction so total and items come
// from the same snapshot; without it, writes between the two statements make
// the page silently disagree with its own total.
func (s *Store) ListJobs(ctx context.Context, jobType string, limit, offset int) ([]Job, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		limit = httputil.DefaultPageSize
	}
	if limit > httputil.MaxPageSize {
		limit = httputil.MaxPageSize
	}
	if offset < 0 {
		offset = 0
	}

	var list []Job
	var total int64
	txErr := database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		var (
			rows  []sqlcgen.SystemAsyncJob
			qErr  error
			count int64
		)
		if jobType != "" {
			count, qErr = q.CountAsyncJobsByType(ctx, jobType)
			if qErr != nil {
				return fmt.Errorf("count jobs: %w", qErr)
			}
			rows, qErr = q.ListAsyncJobsByType(ctx, sqlcgen.ListAsyncJobsByTypeParams{
				Type:   jobType,
				Limit:  int64(limit),
				Offset: int64(offset),
			})
		} else {
			count, qErr = q.CountAllAsyncJobs(ctx)
			if qErr != nil {
				return fmt.Errorf("count jobs: %w", qErr)
			}
			rows, qErr = q.ListAllAsyncJobs(ctx, sqlcgen.ListAllAsyncJobsParams{
				Limit:  int64(limit),
				Offset: int64(offset),
			})
		}
		if qErr != nil {
			return qErr
		}
		total = count
		list = make([]Job, len(rows))
		for i, row := range rows {
			list[i] = mapJob(row)
		}
		return nil
	})
	if txErr != nil {
		return nil, 0, txErr
	}
	if list == nil {
		list = []Job{}
	}
	return list, total, nil
}

// ClaimJob moves a pending job to PROCESSING.
//
// The conditional update is the point where queue ownership is decided: the
// worker only runs a job after winning it, and a concurrent CancelJob can only
// flip the row while it is still PENDING. Exactly one of the two succeeds.
func (s *Store) ClaimJob(ctx context.Context, id string) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	affected, err := sqlcgen.New(db).ClaimAsyncJob(ctx, sqlcgen.ClaimAsyncJobParams{
		CurrentStage: string(StageInitializing),
		UpdatedAt:    time.Now().UTC(),
		ID:           id,
	})
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// UpdateProgress updates the live progress telemetry of an active job.
func (s *Store) UpdateProgress(ctx context.Context, id string, progressPercent int, p ProgressUpdate) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	status := p.Status
	if !status.IsActive() {
		status = StatusProcessing
	}
	return sqlcgen.New(db).UpdateAsyncJobProgress(ctx, sqlcgen.UpdateAsyncJobProgressParams{
		Status:       string(status),
		Progress:     int64(progressPercent),
		Total:        int64(p.Total),
		Processed:    int64(p.Processed),
		Succeeded:    int64(p.Succeeded),
		Failed:       int64(p.Failed),
		CurrentStage: string(p.Stage),
		CurrentFile:  p.CurrentFile,
		UpdatedAt:    time.Now().UTC(),
		ID:           id,
	})
}

// FinishJob records final completion or failure for an active job.
//
// It reports false when the job already reached a terminal state, which is the
// normal outcome of a cancellation that won the race; callers must not treat
// that as an error, and the stored result is left untouched.
func (s *Store) FinishJob(ctx context.Context, id string, outcome FinishOutcome) (bool, error) {
	if !outcome.Status.IsTerminal() {
		return false, fmt.Errorf("finish job: %q is not a terminal status", outcome.Status)
	}
	db, err := s.db()
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	var completed int64
	errorCode := outcome.ErrorCode
	if outcome.Status == StatusCompleted {
		completed = 1
		errorCode = ""
	}
	finishedAt := sql.NullTime{Time: now, Valid: true}
	q := sqlcgen.New(db)
	var (
		affected int64
		qErr     error
	)
	if outcome.ResultJSON != "" {
		affected, qErr = q.FinishAsyncJobWithResult(ctx, sqlcgen.FinishAsyncJobWithResultParams{
			Status:     string(outcome.Status),
			Progress:   completed,
			ErrorCode:  errorCode,
			ResultJson: outcome.ResultJSON,
			UpdatedAt:  now,
			FinishedAt: finishedAt,
			ID:         id,
		})
	} else {
		affected, qErr = q.FinishAsyncJobKeepResult(ctx, sqlcgen.FinishAsyncJobKeepResultParams{
			Status:     string(outcome.Status),
			Progress:   completed,
			ErrorCode:  errorCode,
			UpdatedAt:  now,
			FinishedAt: finishedAt,
			ID:         id,
		})
	}
	if qErr != nil {
		return false, qErr
	}
	return affected > 0, nil
}

// CancelJobRecord flips an active job to CANCELLED without touching its result
// payload, so partial progress already written by the handler survives.
//
// An unknown id yields ErrNotFound; a job that already finished yields
// ErrNotCancellable. Both are decided from the database, not from memory.
func (s *Store) CancelJobRecord(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	q := sqlcgen.New(db)
	affected, err := q.CancelAsyncJob(ctx, sqlcgen.CancelAsyncJobParams{
		UpdatedAt:  now,
		FinishedAt: sql.NullTime{Time: now, Valid: true},
		ID:         id,
	})
	if err != nil {
		return err
	}
	if affected > 0 {
		return nil
	}

	job, err := q.GetAsyncJobStatusByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return fmt.Errorf("%w: status %q", ErrNotCancellable, job.Status)
}

// AbandonJob fails an active job that will never execute (queue overflow or
// shutdown) and records why. It reports false when the job already finished.
func (s *Store) AbandonJob(ctx context.Context, id string, errorCode string) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	affected, err := sqlcgen.New(db).AbandonAsyncJob(ctx, sqlcgen.AbandonAsyncJobParams{
		ErrorCode:  errorCode,
		UpdatedAt:  now,
		FinishedAt: sql.NullTime{Time: now, Valid: true},
		ID:         id,
	})
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// RecoverOrphanJobs marks jobs left unfinished by a previous process as FAILED.
// Stale progress fields are cleared so a FAILED row never reports a file it is
// no longer processing.
func (s *Store) RecoverOrphanJobs(ctx context.Context) (int64, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	return sqlcgen.New(db).RecoverOrphanAsyncJobs(ctx, sqlcgen.RecoverOrphanAsyncJobsParams{
		ErrorCode:  CodeJobInterrupted,
		UpdatedAt:  now,
		FinishedAt: sql.NullTime{Time: now, Valid: true},
	})
}

func mapJob(row sqlcgen.SystemAsyncJob) Job {
	var finishedAt *time.Time
	if row.FinishedAt.Valid {
		t := row.FinishedAt.Time
		finishedAt = &t
	}
	return Job{
		ID:           row.ID,
		Type:         row.Type,
		Status:       JobStatus(row.Status),
		Progress:     int(row.Progress),
		Total:        int(row.Total),
		Processed:    int(row.Processed),
		Succeeded:    int(row.Succeeded),
		Failed:       int(row.Failed),
		CurrentStage: row.CurrentStage,
		CurrentFile:  row.CurrentFile,
		MetadataJSON: row.MetadataJson,
		ErrorCode:    row.ErrorCode,
		ErrorMessage: row.ErrorMessage,
		ResultJSON:   row.ResultJson,
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
		FinishedAt:   finishedAt,
	}
}

func toNullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}
