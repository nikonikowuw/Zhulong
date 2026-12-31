package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/auth/internal/sqlcgen"
)

var (
	// errUserNotFound is returned when no user matches the query.
	errUserNotFound = errors.New("user not found")
	// errUserAlreadyExists is returned when trying to create an administrator when one already exists.
	errUserAlreadyExists = errors.New("user already exists")
)

// UserStore defines persistence operations for user credentials.
type UserStore interface {
	HasUser(ctx context.Context) (bool, error)
	GetByUsername(ctx context.Context, username string) (*User, error)
	GetByID(ctx context.Context, id int64) (*User, error)
	Create(ctx context.Context, user *User) error
}

type sqlcUserStore struct {
	dbProvider database.SQLProvider
}

// NewUserStore constructs a UserStore backed by sqlc and database/sql.
func NewUserStore(dbProvider database.SQLProvider) UserStore {
	return &sqlcUserStore{dbProvider: dbProvider}
}

func (s *sqlcUserStore) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, database.ErrClosed
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, database.ErrClosed
	}
	return db, nil
}

func (s *sqlcUserStore) HasUser(ctx context.Context) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	count, err := sqlcgen.New(db).CountUsers(ctx)
	if err != nil {
		return false, fmt.Errorf("count users: %w", err)
	}
	return count > 0, nil
}

func (s *sqlcUserStore) GetByUsername(ctx context.Context, username string) (*User, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetUserByUsername(ctx, username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user by username: %w", err)
	}
	return mapUser(row), nil
}

func (s *sqlcUserStore) GetByID(ctx context.Context, id int64) (*User, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetUserByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get user by id: %w", err)
	}
	return mapUser(row), nil
}

func (s *sqlcUserStore) Create(ctx context.Context, user *User) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		count, err := q.CountUsers(ctx)
		if err != nil {
			return fmt.Errorf("count existing users: %w", err)
		}
		if count > 0 {
			return errUserAlreadyExists
		}
		now := time.Now().UTC()
		id, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
			Username:     user.Username,
			PasswordHash: user.PasswordHash,
			CreatedAt:    now,
			UpdatedAt:    now,
		})
		if err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		user.ID = id
		user.CreatedAt = now
		user.UpdatedAt = now
		return nil
	})
}

func mapUser(row sqlcgen.User) *User {
	return &User{
		ID:           row.ID,
		Username:     row.Username,
		PasswordHash: row.PasswordHash,
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
	}
}
