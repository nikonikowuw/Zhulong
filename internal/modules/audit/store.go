package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/audit/internal/sqlcgen"
)

// defaultListLimit caps queries that omit Limit, preventing unbounded full-table
// reads and ensuring OFFSET is always paired with LIMIT in SQLite.
const defaultListLimit = 100

// Store provides persistence operations for audit logs.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new audit Store.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db, nil
}

// Create inserts a single audit log entry.
func (s *Store) Create(ctx context.Context, log *AuditLog) error {
	if log == nil {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	normalizeAuditLog(log, time.Now().UTC())
	id, err := sqlcgen.New(db).CreateAuditLog(ctx, sqlcgen.CreateAuditLogParams{
		CreatedAt: log.CreatedAt,
		Ip:        log.IP,
		Username:  log.Username,
		Action:    log.Action,
		Target:    log.Target,
		Detail:    log.Detail,
		Status:    log.Status,
		ErrorMsg:  log.ErrorMsg,
	})
	if err != nil {
		return fmt.Errorf("create audit log: %w", err)
	}
	log.ID = id
	return nil
}

// CreateBatch inserts multiple audit logs in a single transaction.
func (s *Store) CreateBatch(ctx context.Context, logs []*AuditLog) error {
	if len(logs) == 0 {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	validLogs := make([]*AuditLog, 0, len(logs))
	for _, l := range logs {
		if l == nil {
			continue
		}
		normalizeAuditLog(l, now)
		validLogs = append(validLogs, l)
	}
	if len(validLogs) == 0 {
		return nil
	}
	if err := database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		for _, l := range validLogs {
			id, err := q.CreateAuditLog(ctx, sqlcgen.CreateAuditLogParams{
				CreatedAt: l.CreatedAt,
				Ip:        l.IP,
				Username:  l.Username,
				Action:    l.Action,
				Target:    l.Target,
				Detail:    l.Detail,
				Status:    l.Status,
				ErrorMsg:  l.ErrorMsg,
			})
			if err != nil {
				return err
			}
			l.ID = id
		}
		return nil
	}); err != nil {
		return fmt.Errorf("create audit log batch: %w", err)
	}
	return nil
}

// List queries audit logs matching the given filter with pagination.
func (s *Store) List(ctx context.Context, filter Filter) ([]AuditLog, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}

	where, args := buildAuditWhere(filter)

	var total int64
	countSQL := "SELECT COUNT(*) FROM audit_logs" + where
	if err := db.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audit logs: %w", err)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	querySQL := "SELECT id, created_at, ip, username, action, target, detail, status, error_msg FROM audit_logs" +
		where + " ORDER BY created_at DESC, id DESC LIMIT ?"
	queryArgs := append(append([]any{}, args...), limit)
	if filter.Offset > 0 {
		querySQL += " OFFSET ?"
		queryArgs = append(queryArgs, filter.Offset)
	}

	rows, err := db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("find audit logs: %w", err)
	}
	defer rows.Close()

	items := []AuditLog{}
	for rows.Next() {
		var item AuditLog
		if err := rows.Scan(
			&item.ID,
			&item.CreatedAt,
			&item.IP,
			&item.Username,
			&item.Action,
			&item.Target,
			&item.Detail,
			&item.Status,
			&item.ErrorMsg,
		); err != nil {
			return nil, 0, fmt.Errorf("scan audit log: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate audit logs: %w", err)
	}

	return items, total, nil
}

func buildAuditWhere(filter Filter) (string, []any) {
	var conds []string
	var args []any

	switch {
	case len(filter.Actions) > 0:
		placeholders := strings.Repeat("?,", len(filter.Actions))
		conds = append(conds, "action IN ("+placeholders[:len(placeholders)-1]+")")
		for _, action := range filter.Actions {
			args = append(args, action)
		}
	case filter.Action != "":
		conds = append(conds, "action = ?")
		args = append(args, filter.Action)
	}
	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.StartTime != nil && !filter.StartTime.IsZero() {
		conds = append(conds, "created_at >= ?")
		args = append(args, filter.StartTime.UTC())
	}
	if filter.EndTime != nil && !filter.EndTime.IsZero() {
		conds = append(conds, "created_at <= ?")
		args = append(args, filter.EndTime.UTC())
	}

	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// Prune deletes the oldest audit records if the prunable count exceeds
// maxEntries. Returns the number of deleted records.
//
// Records with ActionAuditClear are exempt: they are the audit trail's own
// proof of clearing, so capacity trimming must never remove them. Without the
// exemption the "previous clear records survive" guarantee fails as soon as
// the table grows past maxEntries. Because they are exempt, maxEntries bounds
// the prunable rows only, not the table size.
func (s *Store) Prune(ctx context.Context, maxEntries int) (int64, error) {
	if maxEntries <= 0 {
		return 0, nil
	}

	db, err := s.db()
	if err != nil {
		return 0, err
	}

	q := sqlcgen.New(db)
	prunable, err := q.CountPrunableAuditLogs(ctx, ActionAuditClear)
	if err != nil {
		return 0, fmt.Errorf("count prunable audit logs: %w", err)
	}

	excess := prunable - int64(maxEntries)
	if excess <= 0 {
		return 0, nil
	}

	deleted, err := q.PruneOldestAuditLogs(ctx, sqlcgen.PruneOldestAuditLogsParams{
		Action: ActionAuditClear,
		Limit:  excess,
	})
	if err != nil {
		return 0, fmt.Errorf("prune audit logs: %w", err)
	}

	return deleted, nil
}

// ClearWithAudit removes matching non-audit.clear records and persists the
// clearing event itself in a single transaction.
func (s *Store) ClearWithAudit(ctx context.Context, entry *AuditLog, before *time.Time) (int64, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}

	var cleared int64
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		var delErr error
		if before != nil && !before.IsZero() {
			cleared, delErr = q.ClearPrunableAuditLogsBefore(ctx, sqlcgen.ClearPrunableAuditLogsBeforeParams{
				Action:    ActionAuditClear,
				CreatedAt: before.UTC(),
			})
		} else {
			cleared, delErr = q.ClearAllPrunableAuditLogs(ctx, ActionAuditClear)
		}
		if delErr != nil {
			return fmt.Errorf("clear audit logs: %w", delErr)
		}

		if entry == nil {
			return nil
		}
		entry.Detail = "deleted=" + strconv.FormatInt(cleared, 10)
		normalizeAuditLog(entry, time.Now().UTC())
		id, err := q.CreateAuditLog(ctx, sqlcgen.CreateAuditLogParams{
			CreatedAt: entry.CreatedAt,
			Ip:        entry.IP,
			Username:  entry.Username,
			Action:    entry.Action,
			Target:    entry.Target,
			Detail:    entry.Detail,
			Status:    entry.Status,
			ErrorMsg:  entry.ErrorMsg,
		})
		if err != nil {
			return fmt.Errorf("persist audit clear record: %w", err)
		}
		entry.ID = id
		return nil
	})
	if err != nil {
		return 0, err
	}

	return cleared, nil
}

// normalizeAuditLog fills mandatory defaults on log so direct Store callers
// never trigger the SQLite column default ("admin") or store a zero timestamp.
func normalizeAuditLog(log *AuditLog, now time.Time) {
	log.CreatedAt = normalizeCreatedAt(log.CreatedAt, now)
	if log.Username == "" {
		log.Username = UsernameUnknown
	}
	if log.Status == "" {
		log.Status = StatusSuccess
	}
}

// normalizeCreatedAt returns a UTC creation time, substituting now for a zero
// value so every persisted row carries an explicit timestamp.
func normalizeCreatedAt(createdAt, now time.Time) time.Time {
	if createdAt.IsZero() {
		return now
	}
	return createdAt.UTC()
}
