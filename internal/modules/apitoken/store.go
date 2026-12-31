package apitoken

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/apitoken/internal/sqlcgen"
)

var errDatabaseClosed = database.ErrClosed

// Store manages persistence of API tokens in SQLite.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

// CreateToken inserts a new token inside a transaction that enforces the maxActiveTokens limit.
// Notice: Within database.WithTx, tx MUST be used exclusively to prevent deadlock under MaxOpenConns=1.
func (s *Store) CreateToken(ctx context.Context, token *APIToken) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		activeCount, err := q.CountActiveAPITokens(ctx)
		if err != nil {
			return err
		}
		if activeCount >= maxActiveTokens {
			return errTokenLimitReached
		}

		err = q.CreateAPIToken(ctx, sqlcgen.CreateAPITokenParams{
			ID:         token.ID,
			Name:       token.Name,
			TokenHash:  token.TokenHash,
			MaskedKey:  token.MaskedKey,
			CreatedAt:  token.CreatedAt.UTC(),
			LastUsedAt: toNullTime(token.LastUsedAt),
			RevokedAt:  toNullTime(token.RevokedAt),
		})
		if err != nil {
			if database.IsUniqueConstraintError(err) &&
				(strings.Contains(err.Error(), "api_tokens.name") || strings.Contains(err.Error(), "ux_api_tokens_name")) {
				return errTokenNameConflict
			}
			return err
		}
		return nil
	})
}

// ListTokens returns active tokens (or all tokens including revoked if includeRevoked is true).
func (s *Store) ListTokens(ctx context.Context, includeRevoked bool) ([]APIToken, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	q := sqlcgen.New(db)
	var (
		rows []sqlcgen.ApiToken
		qErr error
	)
	if includeRevoked {
		rows, qErr = q.ListAllAPITokens(ctx)
	} else {
		rows, qErr = q.ListActiveAPITokens(ctx)
	}
	if qErr != nil {
		return nil, qErr
	}

	items := make([]APIToken, len(rows))
	for i, row := range rows {
		items[i] = mapAPIToken(row)
	}
	return items, nil
}

// FindActiveByHash looks up a non-revoked token by its SHA-256 hash.
func (s *Store) FindActiveByHash(ctx context.Context, hash string) (*APIToken, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	row, err := sqlcgen.New(db).GetActiveAPITokenByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errTokenNotFound
		}
		return nil, err
	}
	tok := mapAPIToken(row)
	return &tok, nil
}

// Revoke soft-deletes a token by setting revoked_at. It is idempotent if the token is already revoked.
func (s *Store) Revoke(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	q := sqlcgen.New(db)
	row, err := q.GetAPITokenByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errTokenNotFound
		}
		return err
	}
	if row.RevokedAt.Valid {
		return nil
	}

	return q.RevokeAPIToken(ctx, sqlcgen.RevokeAPITokenParams{
		RevokedAt: sql.NullTime{Time: time.Now().UTC(), Valid: true},
		ID:        id,
	})
}

// TouchLastUsed updates the last_used_at timestamp of a token.
func (s *Store) TouchLastUsed(ctx context.Context, id string, t time.Time) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	return sqlcgen.New(db).TouchAPITokenLastUsed(ctx, sqlcgen.TouchAPITokenLastUsedParams{
		LastUsedAt: sql.NullTime{Time: t.UTC(), Valid: true},
		ID:         id,
	})
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errDatabaseClosed
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errDatabaseClosed
	}
	return db, nil
}

func mapAPIToken(row sqlcgen.ApiToken) APIToken {
	var lastUsedAt *time.Time
	if row.LastUsedAt.Valid {
		t := row.LastUsedAt.Time
		lastUsedAt = &t
	}
	var revokedAt *time.Time
	if row.RevokedAt.Valid {
		t := row.RevokedAt.Time
		revokedAt = &t
	}
	return APIToken{
		ID:         row.ID,
		Name:       row.Name,
		TokenHash:  row.TokenHash,
		MaskedKey:  row.MaskedKey,
		CreatedAt:  row.CreatedAt,
		LastUsedAt: lastUsedAt,
		RevokedAt:  revokedAt,
	}
}

func toNullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}
