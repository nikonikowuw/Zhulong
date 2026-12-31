package database

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"
	"go.uber.org/zap"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migrationRunner interface {
	up(context.Context, *sql.DB) error
}

type embeddedMigrationRunner struct {
	logger *zap.Logger
}

func newMigrationProvider(db *sql.DB) (*goose.Provider, error) {
	subFS, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations directory: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, subFS)
	if err != nil {
		return nil, fmt.Errorf("create goose migration provider: %w", err)
	}
	return provider, nil
}

func (r embeddedMigrationRunner) up(ctx context.Context, db *sql.DB) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	provider, err := newMigrationProvider(db)
	if err != nil {
		return err
	}
	// Do not call provider.Close(): it closes the caller-owned *sql.DB.
	if _, err := provider.Up(ctx); err != nil {
		if r.logger != nil {
			r.logger.Error("database migration failed", zap.Error(err))
		}
		return err
	}
	return nil
}
