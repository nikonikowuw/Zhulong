package systemtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/host/systemtime/internal/sqlcgen"
)

const (
	// configSingletonID is the only row the time configuration ever uses.
	configSingletonID = 1
	// defaultSyncIntervalSeconds matches the migration column default; the
	// service derives its fallback probe interval from this value.
	defaultSyncIntervalSeconds = 900
	defaultTimezone            = "Asia/Shanghai"
)

// Repository manages persistence for system time configurations.
type Repository interface {
	GetConfig(ctx context.Context) (*SystemTimeConfig, error)
	UpdateConfig(ctx context.Context, update TimeConfigUpdate) (*SystemTimeConfig, error)
}

type repositoryImpl struct {
	dbProvider database.SQLProvider
}

// NewRepository creates a new persistence repository for system time configs.
func NewRepository(dbProvider database.SQLProvider) Repository {
	return &repositoryImpl{dbProvider: dbProvider}
}

func (r *repositoryImpl) db() (*sql.DB, error) {
	if r.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := r.dbProvider.SQLDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db, nil
}

func defaultServers() []string {
	return []string{"ntp.aliyun.com", "cn.pool.ntp.org", "pool.ntp.org"}
}

// GetConfig retrieves the singleton time configuration (id=1). When the row is
// missing it returns the in-memory defaults without writing them: the first
// UpdateConfig is what persists the row.
func (r *repositoryImpl) GetConfig(ctx context.Context) (*SystemTimeConfig, error) {
	db, err := r.db()
	if err != nil {
		return nil, err
	}

	row, err := sqlcgen.New(db).GetSystemTimeConfig(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return defaultConfig(), nil
		}
		return nil, fmt.Errorf("query system_time_configs: %w", err)
	}

	// A corrupt or hand-edited column must not brick time management; fall back
	// to the shipped pool and let the next write repair the row.
	servers, err := decodeServers(row.NtpServers)
	if err != nil || len(servers) == 0 {
		servers = defaultServers()
	}
	return &SystemTimeConfig{
		ID:                  row.ID,
		Mode:                row.Mode,
		NTPServersJSON:      row.NtpServers,
		SyncIntervalSeconds: int(row.SyncIntervalSeconds),
		Timezone:            row.Timezone,
		UpdatedAt:           row.UpdatedAt,
		NTPServers:          servers,
	}, nil
}

// UpdateConfig updates or creates the singleton time configuration.
func (r *repositoryImpl) UpdateConfig(ctx context.Context, update TimeConfigUpdate) (*SystemTimeConfig, error) {
	db, err := r.db()
	if err != nil {
		return nil, err
	}

	servers := update.NTPServers
	if len(servers) == 0 {
		servers = defaultServers()
	}
	now := time.Now().UTC()
	serversJSON := encodeServers(servers)

	err = sqlcgen.New(db).UpsertSystemTimeConfig(ctx, sqlcgen.UpsertSystemTimeConfigParams{
		Mode:                update.Mode,
		NtpServers:          serversJSON,
		SyncIntervalSeconds: int64(update.SyncIntervalSeconds),
		Timezone:            update.Timezone,
		UpdatedAt:           now,
	})
	if err != nil {
		return nil, fmt.Errorf("save system_time_configs: %w", err)
	}

	return &SystemTimeConfig{
		ID:                  configSingletonID,
		Mode:                update.Mode,
		NTPServersJSON:      serversJSON,
		SyncIntervalSeconds: update.SyncIntervalSeconds,
		Timezone:            update.Timezone,
		UpdatedAt:           now,
		NTPServers:          servers,
	}, nil
}

// defaultConfig returns the shipped configuration for a database that has no
// row yet. It has no error return: encoding a fixed []string cannot fail.
func defaultConfig() *SystemTimeConfig {
	servers := defaultServers()
	return &SystemTimeConfig{
		ID:                  configSingletonID,
		Mode:                ModeNTP,
		NTPServersJSON:      encodeServers(servers),
		SyncIntervalSeconds: defaultSyncIntervalSeconds,
		Timezone:            defaultTimezone,
		UpdatedAt:           time.Now().UTC(),
		NTPServers:          servers,
	}
}

// encodeServers renders the server pool for the ntp_servers column.
//
// json.Marshal cannot fail for a []string (invalid UTF-8 is replaced, not
// rejected), so the failure is confined to this one defensive branch instead of
// adding an unreachable error path to every caller. "[]" keeps the column valid
// JSON even if that ever stops being true; the read path repairs it to the
// shipped pool.
func encodeServers(servers []string) string {
	encoded, err := json.Marshal(servers)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func decodeServers(encoded string) ([]string, error) {
	var servers []string
	if err := json.Unmarshal([]byte(encoded), &servers); err != nil {
		return nil, fmt.Errorf("decode ntp servers: %w", err)
	}
	if servers == nil {
		servers = []string{}
	}
	return servers, nil
}
