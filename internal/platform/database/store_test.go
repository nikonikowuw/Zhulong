package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratesqlite3 "github.com/golang-migrate/migrate/v4/database/sqlite3"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"go.uber.org/zap"
)

type failingMigrationRunner struct {
	err error
}

func (r failingMigrationRunner) up(context.Context, string) error {
	return r.err
}

func TestOpenAndMigrateCreatesVersionedSchema(t *testing.T) {
	store := New(t.TempDir(), zap.NewNop())
	if err := store.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	if !store.Ready() {
		t.Fatal("database should be ready after migration")
	}

	tableQuery := "SELECT name FROM sqlite_master WHERE type = ? AND name = ?"

	var metadataTable string
	if err := store.db.Raw(tableQuery, "table", "system_metadata").Scan(&metadataTable).Error; err != nil {
		t.Fatalf("query migrated table system_metadata: %v", err)
	}
	if metadataTable != "system_metadata" {
		t.Fatalf("expected migrated system_metadata table, got %q", metadataTable)
	}

	var usersTable string
	if err := store.db.Raw(tableQuery, "table", "users").Scan(&usersTable).Error; err != nil {
		t.Fatalf("query migrated table users: %v", err)
	}
	if usersTable != "users" {
		t.Fatalf("expected migrated users table, got %q", usersTable)
	}

	var camerasTable string
	if err := store.db.Raw(tableQuery, "table", "cameras").Scan(&camerasTable).Error; err != nil {
		t.Fatalf("query migrated table cameras: %v", err)
	}
	if camerasTable != "cameras" {
		t.Fatalf("expected migrated cameras table, got %q", camerasTable)
	}

	var streamsTable string
	if err := store.db.Raw(tableQuery, "table", "camera_streams").Scan(&streamsTable).Error; err != nil {
		t.Fatalf("query migrated table camera_streams: %v", err)
	}
	if streamsTable != "camera_streams" {
		t.Fatalf("expected migrated camera_streams table, got %q", streamsTable)
	}

	var auditLogsTable string
	if err := store.db.Raw(tableQuery, "table", "audit_logs").Scan(&auditLogsTable).Error; err != nil {
		t.Fatalf("query migrated table audit_logs: %v", err)
	}
	if auditLogsTable != "audit_logs" {
		t.Fatalf("expected migrated audit_logs table, got %q", auditLogsTable)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if store.Ready() {
		t.Fatal("database should not be ready after Close")
	}
}

func TestGORMClockUsesUTC(t *testing.T) {
	store := New(t.TempDir(), zap.NewNop())
	if err := store.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	if got := store.db.NowFunc(); got.Location() != time.UTC {
		t.Fatalf("expected GORM clock in UTC, got %s", got.Location())
	}
}

func TestSystemMetadataTimestampDefaults(t *testing.T) {
	store := New(t.TempDir(), zap.NewNop())
	if err := store.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	const key = "test.setting"
	if err := store.db.Exec("INSERT INTO system_metadata (key, value) VALUES (?, ?)", key, "before").Error; err != nil {
		t.Fatalf("insert setting: %v", err)
	}
	var createdAt, updatedAt string
	row := store.db.Raw("SELECT created_at, updated_at FROM system_metadata WHERE key = ?", key).Row()
	if err := row.Scan(&createdAt, &updatedAt); err != nil {
		t.Fatalf("read timestamps: %v", err)
	}
	if createdAt == "" || updatedAt == "" {
		t.Fatalf("expected insert timestamps, got created_at=%q updated_at=%q", createdAt, updatedAt)
	}
}

func TestMigrationFailureClosesDatabase(t *testing.T) {
	migrationError := errors.New("injected migration failure")
	store := newWithMigrator(t.TempDir(), zap.NewNop(), failingMigrationRunner{err: migrationError})

	err := store.OpenAndMigrate(context.Background())
	if !errors.Is(err, migrationError) {
		t.Fatalf("expected migration failure, got %v", err)
	}
	if store.Ready() {
		t.Fatal("database must not become ready after migration failure")
	}
	if store.db != nil {
		t.Fatal("GORM connection must be closed after migration failure")
	}
}

func TestOpenAndMigrateRejectsUnusableDataDirectory(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("create file: %v", err)
	}

	store := New(filePath, zap.NewNop())
	if err := store.OpenAndMigrate(context.Background()); err == nil {
		t.Fatal("expected directory creation error")
	}
	if store.Ready() {
		t.Fatal("database must not be ready")
	}
}

func TestAuditLogsMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test_migrate.db")
	dsn := fmt.Sprintf("file:%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 4
	if err := migrator.Migrate(4); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(4): %v", err)
	}

	tableQuery := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'audit_logs'"
	indexQuery := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name LIKE 'idx_audit_logs_%'"

	// Verify audit_logs table and indexes exist
	var count int
	if err := db.QueryRow(tableQuery).Scan(&count); err != nil {
		t.Fatalf("query audit_logs table: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected audit_logs table after Up, got count=%d", count)
	}

	var indexCount int
	if err := db.QueryRow(indexQuery).Scan(&indexCount); err != nil {
		t.Fatalf("query audit_logs indexes: %v", err)
	}
	if indexCount != 3 {
		t.Fatalf("expected 3 audit_logs indexes after Up, got %d", indexCount)
	}

	// 2. Rollback migration 4 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	// Verify audit_logs table and indexes are dropped
	if err := db.QueryRow(tableQuery).Scan(&count); err != nil {
		t.Fatalf("query audit_logs table after down: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected audit_logs table to be dropped after rollback, got count=%d", count)
	}

	if err := db.QueryRow(indexQuery).Scan(&indexCount); err != nil {
		t.Fatalf("query audit_logs indexes after down: %v", err)
	}
	if indexCount != 0 {
		t.Fatalf("expected 0 audit_logs indexes after rollback, got %d", indexCount)
	}

	// 3. Re-apply migration 4 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	// Verify audit_logs table exists again
	if err := db.QueryRow(tableQuery).Scan(&count); err != nil {
		t.Fatalf("query audit_logs table after re-up: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected audit_logs table after re-Up, got count=%d", count)
	}
}

func TestSystemTimeConfigsMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_5.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 5
	if err := migrator.Migrate(5); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(5): %v", err)
	}

	checkTableQuery := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'system_time_configs'"

	// Verify system_time_configs table exists
	var count int
	if err := db.QueryRow(checkTableQuery).Scan(&count); err != nil {
		t.Fatalf("query system_time_configs table: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected system_time_configs table after Up, got count=%d", count)
	}

	// 2. Rollback migration 5 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	// Verify system_time_configs table is dropped
	if err := db.QueryRow(checkTableQuery).Scan(&count); err != nil {
		t.Fatalf("query system_time_configs table after down: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected system_time_configs table to be dropped after rollback, got count=%d", count)
	}

	// 3. Re-apply migration 5 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	if err := db.QueryRow(checkTableQuery).Scan(&count); err != nil {
		t.Fatalf("query system_time_configs table after re-up: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected system_time_configs table after re-Up, got count=%d", count)
	}
}

func TestAlgorithmTablesMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_7.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 7 (algorithm tables live in 000007)
	if err := migrator.Migrate(7); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(7): %v", err)
	}

	checkTableQuery := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?"

	// Verify algorithm tables exist
	tables := []string{"algorithms", "analysis_tasks"}
	for _, tbl := range tables {
		var count int
		if err := db.QueryRow(checkTableQuery, tbl).Scan(&count); err != nil {
			t.Fatalf("query table %s: %v", tbl, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s after Up, got count=%d", tbl, count)
		}
	}

	// 2. Rollback migration 7 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	// Verify algorithm tables are dropped
	for _, tbl := range tables {
		var count int
		if err := db.QueryRow(checkTableQuery, tbl).Scan(&count); err != nil {
			t.Fatalf("query table %s after down: %v", tbl, err)
		}
		if count != 0 {
			t.Fatalf("expected table %s to be dropped after rollback, got count=%d", tbl, count)
		}
	}

	// 3. Re-apply migration 6 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	for _, tbl := range tables {
		var count int
		if err := db.QueryRow(checkTableQuery, tbl).Scan(&count); err != nil {
			t.Fatalf("query table %s after re-up: %v", tbl, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s after re-Up, got count=%d", tbl, count)
		}
	}
}

func TestPersonsTablesMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_6.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 6 (persons tables live in 000006)
	if err := migrator.Migrate(6); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(6): %v", err)
	}

	checkTableQuery := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?"

	// Verify person tables exist
	tables := []string{"persons", "person_faces"}
	for _, tbl := range tables {
		var count int
		if err := db.QueryRow(checkTableQuery, tbl).Scan(&count); err != nil {
			t.Fatalf("query table %s: %v", tbl, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s after Up, got count=%d", tbl, count)
		}
	}

	// 2. Rollback migration 6 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	// Verify person tables are dropped
	for _, tbl := range tables {
		var count int
		if err := db.QueryRow(checkTableQuery, tbl).Scan(&count); err != nil {
			t.Fatalf("query table %s after down: %v", tbl, err)
		}
		if count != 0 {
			t.Fatalf("expected table %s to be dropped after rollback, got count=%d", tbl, count)
		}
	}

	// 3. Re-apply migration 7 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	for _, tbl := range tables {
		var count int
		if err := db.QueryRow(checkTableQuery, tbl).Scan(&count); err != nil {
			t.Fatalf("query table %s after re-up: %v", tbl, err)
		}
		if count != 1 {
			t.Fatalf("expected table %s after re-Up, got count=%d", tbl, count)
		}
	}
}

func TestPrimaryFaceIDMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_8.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 8
	if err := migrator.Migrate(8); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(8): %v", err)
	}

	hasColumn := func() bool {
		rows, err := db.Query("PRAGMA table_info(persons)")
		if err != nil {
			t.Fatalf("query table_info(persons): %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dfltValue sql.NullString
			if err := rows.Scan(
				&cid,
				&name,
				&ctype,
				&notnull,
				&dfltValue,
				&pk,
			); err != nil {
				t.Fatalf("scan pragma row: %v", err)
			}
			if name == "primary_face_id" {
				return true
			}
		}
		return false
	}

	if !hasColumn() {
		t.Fatalf("expected primary_face_id column in persons table after Up(8)")
	}

	// 2. Rollback migration 8 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	if hasColumn() {
		t.Fatalf("expected primary_face_id column to be removed after Steps(-1)")
	}

	// 3. Re-apply migration 8 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	if !hasColumn() {
		t.Fatalf("expected primary_face_id column to be restored after re-Up(1)")
	}
}

func TestMigration000009_DecouplePersonID(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test_migrate_09.db")

	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 8
	if err := migrator.Migrate(8); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(8): %v", err)
	}

	// Insert test data: one person where person_id == id (dummy), one where person_id == "EMP_001"
	if _, err := db.Exec(`INSERT INTO persons (id, person_id, name) VALUES ('p_dummy', 'p_dummy', 'Dummy');`); err != nil {
		t.Fatalf("insert dummy person: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO persons (id, person_id, name) VALUES ('p_real', 'EMP_001', 'Real');`); err != nil {
		t.Fatalf("insert real person: %v", err)
	}
	// Insert face for p_dummy to verify CASCADE did not delete faces
	insertFaceSQL := `INSERT INTO person_faces (id, person_id, feature_vector) VALUES ('f_1', 'p_dummy', x'0001');`
	if _, err := db.Exec(insertFaceSQL); err != nil {
		t.Fatalf("insert face: %v", err)
	}
	// Enrolling a face auto-assigns it as the primary face, so a realistic
	// pre-migration row carries a non-NULL primary_face_id. Migration 9 recreates
	// persons while person_faces still references it, and with foreign keys ON
	// this is exactly the state that used to make the upgrade fail.
	if _, err := db.Exec(`UPDATE persons SET primary_face_id = 'f_1' WHERE id = 'p_dummy';`); err != nil {
		t.Fatalf("assign primary face: %v", err)
	}

	// 2. Apply migration 9
	if err := migrator.Migrate(9); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(9): %v", err)
	}

	// Verify p_dummy now has NULL person_id
	var dummyPersonID sql.NullString
	if err := db.QueryRow(`SELECT person_id FROM persons WHERE id = 'p_dummy'`).Scan(&dummyPersonID); err != nil {
		t.Fatalf("query dummy person_id: %v", err)
	}
	if dummyPersonID.Valid {
		t.Fatalf("expected p_dummy person_id to be NULL, got %q", dummyPersonID.String)
	}

	// Verify p_real preserved "EMP_001"
	var realPersonID sql.NullString
	if err := db.QueryRow(`SELECT person_id FROM persons WHERE id = 'p_real'`).Scan(&realPersonID); err != nil {
		t.Fatalf("query real person_id: %v", err)
	}
	if !realPersonID.Valid || realPersonID.String != "EMP_001" {
		t.Fatalf("expected p_real person_id 'EMP_001', got %v", realPersonID)
	}

	// Verify f_1 was preserved in person_faces
	var faceCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM person_faces WHERE id = 'f_1'`).Scan(&faceCount); err != nil {
		t.Fatalf("query face count: %v", err)
	}
	if faceCount != 1 {
		t.Fatalf("expected face f_1 to be preserved, got count %d", faceCount)
	}

	// Verify the primary face pointer survived the table recreation
	var dummyPrimaryFace sql.NullString
	if err := db.QueryRow(`SELECT primary_face_id FROM persons WHERE id = 'p_dummy'`).Scan(&dummyPrimaryFace); err != nil {
		t.Fatalf("query dummy primary_face_id: %v", err)
	}
	if !dummyPrimaryFace.Valid || dummyPrimaryFace.String != "f_1" {
		t.Fatalf("expected p_dummy primary_face_id 'f_1', got %v", dummyPrimaryFace)
	}

	// Verify multiple NULL person_ids do not conflict
	if _, err := db.Exec(`INSERT INTO persons (id, person_id, name) VALUES ('p_null_2', NULL, 'Null2');`); err != nil {
		t.Fatalf("insert second null person_id failed: %v", err)
	}

	// Verify duplicate non-null person_id conflicts
	if _, err := db.Exec(`INSERT INTO persons (id, person_id, name) VALUES ('p_dup', 'EMP_001', 'Dup');`); err == nil {
		t.Fatalf("expected duplicate EMP_001 to fail UNIQUE constraint, but succeeded")
	}

	// 3. Rollback migration 9 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	// In migration 8 schema, NULL person_ids should have fallen back to COALESCE(person_id, id)
	var rolledBackID sql.NullString
	if err := db.QueryRow(`SELECT person_id FROM persons WHERE id = 'p_dummy'`).Scan(&rolledBackID); err != nil {
		t.Fatalf("query rolled back person_id: %v", err)
	}
	if !rolledBackID.Valid || rolledBackID.String != "p_dummy" {
		t.Fatalf("expected rolled back person_id 'p_dummy', got %v", rolledBackID)
	}

	primaryFaceSQL := `SELECT primary_face_id FROM persons WHERE id = 'p_dummy'`

	// The down migration recreates persons too, so the primary face pointer and
	// the enrolled face must both survive the round trip.
	var rolledBackPrimaryFace sql.NullString
	if err := db.QueryRow(primaryFaceSQL).Scan(&rolledBackPrimaryFace); err != nil {
		t.Fatalf("query rolled back primary_face_id: %v", err)
	}
	if !rolledBackPrimaryFace.Valid || rolledBackPrimaryFace.String != "f_1" {
		t.Fatalf("expected rolled back primary_face_id 'f_1', got %v", rolledBackPrimaryFace)
	}
	var rolledBackFaceCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM person_faces WHERE id = 'f_1'`).Scan(&rolledBackFaceCount); err != nil {
		t.Fatalf("query rolled back face count: %v", err)
	}
	if rolledBackFaceCount != 1 {
		t.Fatalf("expected face f_1 to survive the down migration, got count %d", rolledBackFaceCount)
	}

	// 4. Re-apply migration 9 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	// The re-applied up migration must preserve the pointer as well.
	var reappliedPrimaryFace sql.NullString
	if err := db.QueryRow(primaryFaceSQL).Scan(&reappliedPrimaryFace); err != nil {
		t.Fatalf("query re-applied primary_face_id: %v", err)
	}
	if !reappliedPrimaryFace.Valid || reappliedPrimaryFace.String != "f_1" {
		t.Fatalf("expected re-applied primary_face_id 'f_1', got %v", reappliedPrimaryFace)
	}
}

func TestMigration000010NormalizeAuditActions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test_migration_10.db")
	db, err := sql.Open("sqlite3", fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000", dbPath))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 9
	if err := migrator.Migrate(9); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(9): %v", err)
	}

	// Insert legacy audit log actions
	legacyRecords := []string{
		"system.time.update_config",
		"system.time.ntp_sync",
		"system.time.manual_set",
		"system.time.rtc_heal",
		"system.storage.update_config",
		"system.storage.manual_cleanup",
		"system.storage.test_path",
		"system.storage.path_test",
		"system.storage.emergency_stop",
		"system.storage.emergency_resume",
		"camera.create", // should remain untouched
	}
	insertLegacyQuery := `INSERT INTO audit_logs
		(id, action, target, detail, status)
		VALUES (?, ?, 'target', '', 'success')`
	for i, action := range legacyRecords {
		if _, err := db.Exec(insertLegacyQuery, i+1, action); err != nil {
			t.Fatalf("insert legacy audit log %q: %v", action, err)
		}
	}

	// 2. Apply migration 10
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}

	// Verify actions are normalized
	expectedNormalized := map[int]string{
		1:  "time.update_config",
		2:  "time.ntp_sync",
		3:  "time.manual_set",
		4:  "time.rtc_heal",
		5:  "storage.update_config",
		6:  "storage.manual_cleanup",
		7:  "storage.test_path",
		8:  "storage.test_path",
		9:  "storage.emergency_stop",
		10: "storage.emergency_resume",
		11: "camera.create",
	}
	for id, expectedAction := range expectedNormalized {
		var action string
		if err := db.QueryRow(`SELECT action FROM audit_logs WHERE id = ?`, id).Scan(&action); err != nil {
			t.Fatalf("query normalized action for id %d: %v", id, err)
		}
		if action != expectedAction {
			t.Errorf(
				"id %d: expected action %q, got %q",
				id,
				expectedAction,
				action,
			)
		}
	}

	// 3. Rollback migration 10
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}

	// Verify rollback restored legacy prefix
	var rolledBackAction string
	if err := db.QueryRow(`SELECT action FROM audit_logs WHERE id = 2`).Scan(&rolledBackAction); err != nil {
		t.Fatalf("query rolled back action: %v", err)
	}
	if rolledBackAction != "system.time.ntp_sync" {
		t.Errorf("expected rolled back action 'system.time.ntp_sync', got %q", rolledBackAction)
	}

	// 4. Re-apply migration 10
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}
}

func TestPerceptionAndAlarmTablesMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_11.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 11
	if err := migrator.Migrate(11); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(11): %v", err)
	}

	tableExists := func(tableName string) bool {
		var name string
		err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tableName).Scan(&name)
		return err == nil && name == tableName
	}

	for _, tbl := range []string{"recognitions", "alarms", "captures"} {
		if !tableExists(tbl) {
			t.Errorf("expected table %s to exist after migration 11 up", tbl)
		}
	}

	// 2. Roll back migration 11
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator rollback (-1): %v", err)
	}

	for _, tbl := range []string{"recognitions", "alarms", "captures"} {
		if tableExists(tbl) {
			t.Errorf("expected table %s to be dropped after migration 11 down", tbl)
		}
	}

	// 3. Re-apply migration 11
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator re-apply (1): %v", err)
	}

	for _, tbl := range []string{"recognitions", "alarms", "captures"} {
		if !tableExists(tbl) {
			t.Errorf("expected table %s to exist after re-applying migration 11 up", tbl)
		}
	}
}

func TestRegionConfigMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_12.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 12
	if err := migrator.Migrate(12); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(12): %v", err)
	}

	columnExists := func(tableName, colName string) bool {
		rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
		if err != nil {
			return false
		}
		defer rows.Close()
		for rows.Next() {
			var cid int
			var name, colType string
			var notnull, pk int
			var dfltValue sql.NullString
			if err := rows.Scan(
				&cid,
				&name,
				&colType,
				&notnull,
				&dfltValue,
				&pk,
			); err == nil && name == colName {
				return true
			}
		}
		return false
	}

	if !columnExists("analysis_tasks", "region_config_json") {
		t.Errorf("expected region_config_json column on analysis_tasks after migration 12 up")
	}

	// 2. Roll back migration 12
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator rollback (-1): %v", err)
	}

	if columnExists("analysis_tasks", "region_config_json") {
		t.Errorf("expected region_config_json column to be dropped after migration 12 down")
	}

	// 3. Re-apply migration 12
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator re-apply (1): %v", err)
	}

	if !columnExists("analysis_tasks", "region_config_json") {
		t.Errorf("expected region_config_json column on analysis_tasks after re-applying migration 12 up")
	}
}

func TestChannelMultiAlgoTaskMigrationSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_13.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}

	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}

	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 12
	if err := migrator.Migrate(12); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(12): %v", err)
	}

	// Insert parent algorithms
	_, err = db.Exec(`
		INSERT INTO algorithms (id, name, version, task_type, category, target_arch, target_device, compute_cost)
		VALUES 
			('algo_1', 'Algorithm 1', '1.0.0', 'detection', 'general', 'x86_64', 'cpu', 10),
			('algo_2', 'Algorithm 2', '1.0.0', 'recognition', 'face', 'x86_64', 'cpu', 20)
	`)
	if err != nil {
		t.Fatalf("insert algorithms: %v", err)
	}

	// Insert old flat analysis_tasks:
	// cam_1 has 2 algorithms (algo_1 enabled, algo_2 disabled), algo_1 has region_config_json
	// cam_2 has 1 algorithm (algo_1 enabled)
	_, err = db.Exec(`
		INSERT INTO analysis_tasks (
			id, camera_id, algorithm_id, enabled, sample_fps,
			config_json, region_config_json, created_at, updated_at
		) VALUES 
			('task_01ARZ3NDEKTSV4RRFFQ69G5FAV', 'cam_1', 'algo_1', 1, 10,
			 '{"thresh":0.5}', '{"roi":[[0.1,0.1,0.9,0.9]]}',
			 '2026-10-18 10:00:00', '2026-10-18 10:00:00'),
			('task_01ARZ3NDEKTSV4RRFFQ69G5FAW', 'cam_1', 'algo_2', 0, 5,
			 '{}', '{}',
			 '2026-10-18 10:05:00', '2026-10-18 10:05:00'),
			('task_01ARZ3NDEKTSV4RRFFQ69G5FAX', 'cam_2', 'algo_1', 1, 15,
			 '{"thresh":0.8}', '{"mask":[[0.2,0.2,0.5,0.5]]}',
			 '2026-10-18 11:00:00', '2026-10-18 11:00:00')
	`)
	if err != nil {
		t.Fatalf("insert test tasks at v12: %v", err)
	}

	// 2. Run migration 13 up
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator step up (1) to 13: %v", err)
	}

	// Verify analysis_tasks has 2 rows (1 per camera)
	var taskCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM analysis_tasks").Scan(&taskCount); err != nil {
		t.Fatalf("count analysis_tasks: %v", err)
	}
	if taskCount != 2 {
		t.Fatalf("expected 2 analysis_tasks (1 per camera), got %d", taskCount)
	}

	// Verify task_algorithms has 3 rows
	var detailCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM task_algorithms").Scan(&detailCount); err != nil {
		t.Fatalf("count task_algorithms: %v", err)
	}
	if detailCount != 3 {
		t.Fatalf("expected 3 task_algorithms rows, got %d", detailCount)
	}

	// Verify cam_1's task id reuses MIN(id): 'task_01ARZ3NDEKTSV4RRFFQ69G5FAV'
	var cam1TaskID string
	var cam1Enabled bool
	queryCam1 := "SELECT id, enabled FROM analysis_tasks WHERE camera_id = 'cam_1'"
	if err := db.QueryRow(queryCam1).Scan(&cam1TaskID, &cam1Enabled); err != nil {
		t.Fatalf("query cam_1 task: %v", err)
	}
	if cam1TaskID != "task_01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Errorf("expected cam_1 task id to be task_01ARZ3NDEKTSV4RRFFQ69G5FAV, got %s", cam1TaskID)
	}
	if !cam1Enabled {
		t.Errorf("expected cam_1 master enabled to be true (MAX(enabled))")
	}

	// Verify region_config_json is preserved on task_algorithms
	var algo1Region string
	queryAlgo1 := "SELECT region_config_json FROM task_algorithms WHERE id = 'task_01ARZ3NDEKTSV4RRFFQ69G5FAV'"
	if err := db.QueryRow(queryAlgo1).Scan(&algo1Region); err != nil {
		t.Fatalf("query algo1 region: %v", err)
	}
	if algo1Region != `{"roi":[[0.1,0.1,0.9,0.9]]}` {
		t.Errorf("expected preserved region_config_json, got %s", algo1Region)
	}

	// Verify foreign key integrity
	var fkCheck string
	if err := db.QueryRow("PRAGMA foreign_key_check").Scan(&fkCheck); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("foreign_key_check failed: %v", err)
	}

	// 3. Roll back migration 13 (step down -1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator step down (-1) from 13: %v", err)
	}

	// Verify analysis_tasks is restored to 3 rows
	if err := db.QueryRow("SELECT COUNT(*) FROM analysis_tasks").Scan(&taskCount); err != nil {
		t.Fatalf("count restored analysis_tasks: %v", err)
	}
	if taskCount != 3 {
		t.Fatalf("expected 3 restored analysis_tasks, got %d", taskCount)
	}

	// Verify algo_2 for cam_1 still has enabled=0
	var cam1Algo2Enabled bool
	queryAlgo2 := "SELECT enabled FROM analysis_tasks WHERE camera_id = 'cam_1' AND algorithm_id = 'algo_2'"
	if err := db.QueryRow(queryAlgo2).Scan(&cam1Algo2Enabled); err != nil {
		t.Fatalf("query restored cam_1 algo_2: %v", err)
	}
	if cam1Algo2Enabled {
		t.Errorf("expected cam_1 algo_2 enabled to remain false after rollback")
	}

	// 4. Re-apply migration 13
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator re-apply (1) to 13: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM task_algorithms").Scan(&detailCount); err != nil {
		t.Fatalf("count task_algorithms after re-apply: %v", err)
	}
	if detailCount != 3 {
		t.Fatalf("expected 3 task_algorithms after re-apply, got %d", detailCount)
	}
}

// TestMigration000014_PerceptionForeignKeys locks down the three reference-integrity
// fixes introduced by migration 14. Each assertion corresponds to a defect that was
// reproduced against the pre-14 schema:
//
//  1. An empty algorithm_id must be storable (it means "source not annotated").
//     Before 14 the NOT NULL + REFERENCES combination rejected it, and
//     record.Service swallowed the error, silently dropping every such record.
//  2. Deleting a camera that has perception records must succeed and cascade them.
//     Before 14 the bare REFERENCES cameras(id) made such cameras永久 undeletable.
//  3. Deleting an algorithm that produced records must succeed and cascade them.
func TestMigration000014_PerceptionForeignKeys(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test_migrate_14.db")

	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// Bring the schema to 13, i.e. the state that shipped with the defects.
	if err := migrator.Migrate(13); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(13): %v", err)
	}

	// Seed prerequisite rows plus one record per table.
	for _, stmt := range []string{
		`INSERT INTO cameras (id, name, enabled, revision, created_at, updated_at)
		 VALUES ('cam_a', 'A', 1, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO cameras (id, name, enabled, revision, created_at, updated_at)
		 VALUES ('cam_b', 'B', 1, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO algorithms (id, name, version, task_type, category, target_arch,
		   target_device, compute_cost, memory_mb, description, manifest_json,
		   config_schema_json, status, previous_version, created_at, updated_at)
		 VALUES ('algo_a', 'Det', '1.0.0', 'detection', 'safety', 'aarch64', 'rknn',
		   10, 64, '', '{}', '{}', 'ACTIVE', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO recognitions (id, camera_id, algorithm_id, pts, captured_at, created_at)
		 VALUES ('rec_a', 'cam_a', 'algo_a', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO alarms (id, camera_id, algorithm_id, alarm_type, pts, captured_at, created_at)
		 VALUES ('alm_a', 'cam_a', 'algo_a', 'fire', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO captures (id, camera_id, target_type, pts, captured_at, created_at)
		 VALUES ('cap_a', 'cam_a', 'person', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO captures (id, camera_id, target_type, pts, captured_at, created_at)
		 VALUES ('cap_b', 'cam_b', 'person', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	// Apply migrations 14 and 15. 14 relaxed the algorithm_id constraint, 15
	// replaced its ON DELETE CASCADE with ON DELETE SET NULL and added the
	// algorithm_name / algorithm_version snapshots. The assertions below target
	// the post-15 schema, which is the one that ships.
	if err := migrator.Migrate(16); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(16): %v", err)
	}

	// ── Defect 1: unattributed records (NULL algorithm_id) are storable ────
	// NULL is the only value SQLite skips foreign-key validation for; an empty
	// string would still be checked against algorithms(id) and rejected.
	if _, err := db.Exec(`INSERT INTO recognitions
		(id, camera_id, algorithm_id, pts, captured_at, created_at)
		VALUES ('rec_unattributed', 'cam_a', NULL, 2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("NULL algorithm_id must be storable after migration 14: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO alarms
		(id, camera_id, algorithm_id, alarm_type, pts, captured_at, created_at)
		VALUES ('alm_unattributed', 'cam_a', NULL, 'fire', 2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("NULL algorithm_id must be storable in alarms: %v", err)
	}

	// A non-empty but nonexistent algorithm must still be rejected: the fix
	// relaxes "not empty", it does not disable referential integrity.
	if _, err := db.Exec(`INSERT INTO recognitions
		(id, camera_id, algorithm_id, pts, captured_at, created_at)
		VALUES ('rec_bogus', 'cam_a', 'no_such_algo', 3, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Fatal("nonexistent algorithm_id must still violate the foreign key")
	}

	// ── Defect 2: camera deletion cascades perception records ─────────────
	if _, err := db.Exec(`DELETE FROM cameras WHERE id = 'cam_b'`); err != nil {
		t.Fatalf("deleting a camera with perception records must succeed: %v", err)
	}
	var orphanCaptures int
	if err := db.QueryRow(`SELECT COUNT(*) FROM captures WHERE camera_id = 'cam_b'`).Scan(&orphanCaptures); err != nil {
		t.Fatalf("count orphan captures: %v", err)
	}
	if orphanCaptures != 0 {
		t.Errorf("expected cascade to remove captures of deleted camera, %d left", orphanCaptures)
	}
	// Records of the surviving camera must be untouched.
	var keptCaptures int
	if err := db.QueryRow(`SELECT COUNT(*) FROM captures WHERE camera_id = 'cam_a'`).Scan(&keptCaptures); err != nil {
		t.Fatalf("count kept captures: %v", err)
	}
	if keptCaptures != 1 {
		t.Errorf("expected cam_a's capture to survive, got %d", keptCaptures)
	}

	// ── Defect 3: algorithm deletion PRESERVES perception records ─────────
	// 卸载算法是卸载工具，不是销毁历史。记录必须留着，只把来源引用置 NULL，
	// 并依赖 algorithm_name / algorithm_version 快照回答「这批告警是谁产生的」。
	// 迁移 14 曾经错误地用了 ON DELETE CASCADE，15 纠正为 SET NULL。
	//
	// 模拟卸载前的状态：写入时快照了名称与版本。
	if _, err := db.Exec(`UPDATE recognitions
		SET algorithm_name = 'Det', algorithm_version = '1.0.0'
		WHERE algorithm_id = 'algo_a'`); err != nil {
		t.Fatalf("seed algorithm snapshot on recognitions: %v", err)
	}
	if _, err := db.Exec(`UPDATE alarms
		SET algorithm_name = 'Det', algorithm_version = '1.0.0'
		WHERE algorithm_id = 'algo_a'`); err != nil {
		t.Fatalf("seed algorithm snapshot on alarms: %v", err)
	}

	if _, err := db.Exec(`DELETE FROM algorithms WHERE id = 'algo_a'`); err != nil {
		t.Fatalf("deleting an algorithm with perception records must succeed: %v", err)
	}

	// 记录仍在，且来源引用被置 NULL。
	var algoRecs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM recognitions
		WHERE id = 'rec_a' AND algorithm_id IS NULL`).Scan(&algoRecs); err != nil {
		t.Fatalf("count surviving recognitions: %v", err)
	}
	if algoRecs != 1 {
		t.Errorf("perception record must survive algorithm deletion with NULL algorithm_id, got %d", algoRecs)
	}
	var algoAlarms int
	if err := db.QueryRow(`SELECT COUNT(*) FROM alarms
		WHERE id = 'alm_a' AND algorithm_id IS NULL`).Scan(&algoAlarms); err != nil {
		t.Fatalf("count surviving alarms: %v", err)
	}
	if algoAlarms != 1 {
		t.Errorf("alarm must survive algorithm deletion with NULL algorithm_id, got %d", algoAlarms)
	}

	// 快照仍能回答「哪个算法产生的」—— 这正是冗余列的全部意义。
	var snapName, snapVersion string
	if err := db.QueryRow(`SELECT algorithm_name, algorithm_version FROM recognitions
		WHERE id = 'rec_a'`).Scan(&snapName, &snapVersion); err != nil {
		t.Fatalf("read algorithm snapshot: %v", err)
	}
	if snapName != "Det" || snapVersion != "1.0.0" {
		t.Errorf("algorithm snapshot lost after uninstall: name=%q version=%q", snapName, snapVersion)
	}

	// The unattributed rows survive untouched.
	var unattributed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM recognitions WHERE algorithm_id IS NULL`).Scan(&unattributed); err != nil {
		t.Fatalf("count unattributed recognitions: %v", err)
	}
	if unattributed != 2 {
		t.Errorf("expected both unattributed recognitions to survive, got %d", unattributed)
	}
}

// TestMigration000016_CaptureAlgorithmRef locks down the captures-side algorithm
// attribution added by migration 16. Unlike recognitions/alarms (which needed a
// table rebuild to fix their foreign keys), captures was a plain ADD COLUMN, so
// the interesting assertions are the column defaults and the SET NULL semantics.
func TestMigration000016_CaptureAlgorithmRef(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test_migrate_16.db")

	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Schema to 15, seed a capture written before the column existed.
	if err := migrator.Migrate(15); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(15): %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO cameras (id, name, enabled, revision, created_at, updated_at)
		 VALUES ('cam_c', 'C', 1, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO algorithms (id, name, version, task_type, category, target_arch,
		   target_device, compute_cost, memory_mb, description, manifest_json,
		   config_schema_json, status, previous_version, created_at, updated_at)
		 VALUES ('algo_c', 'Intrusion', '3.2.1', 'detection', 'security', 'aarch64',
		   'rknn', 10, 64, '', '{}', '{}', 'ACTIVE', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO captures (id, camera_id, target_type, pts, captured_at, created_at)
		 VALUES ('cap_legacy', 'cam_c', 'person', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}

	// 2. Apply migration 16.
	if err := migrator.Migrate(16); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(16): %v", err)
	}

	// 3. The legacy row survives with NULL id and empty snapshots: historical
	//    captures cannot be attributed retroactively, and guessing would be worse
	//    than leaving it unknown.
	var legacyAlgoID sql.NullString
	var legacyName, legacyVersion string
	if err := db.QueryRow(`SELECT algorithm_id, algorithm_name, algorithm_version
		FROM captures WHERE id = 'cap_legacy'`).
		Scan(&legacyAlgoID, &legacyName, &legacyVersion); err != nil {
		t.Fatalf("read legacy capture: %v", err)
	}
	if legacyAlgoID.Valid {
		t.Errorf("legacy capture must keep NULL algorithm_id, got %q", legacyAlgoID.String)
	}
	if legacyName != "" || legacyVersion != "" {
		t.Errorf("legacy capture must not have guessed snapshots, got name=%q version=%q",
			legacyName, legacyVersion)
	}

	// 4. A new capture can carry full attribution.
	if _, err := db.Exec(`INSERT INTO captures
		(id, camera_id, algorithm_id, algorithm_name, algorithm_version,
		 target_type, pts, captured_at, created_at)
		VALUES ('cap_new', 'cam_c', 'algo_c', 'Intrusion', '3.2.1',
		        'person', 2, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("insert attributed capture: %v", err)
	}

	// 5. Uninstalling the algorithm must NOT delete the capture — it only clears
	//    the reference, exactly like recognitions/alarms.
	if _, err := db.Exec(`DELETE FROM algorithms WHERE id = 'algo_c'`); err != nil {
		t.Fatalf("uninstall algorithm: %v", err)
	}
	var newAlgoID sql.NullString
	var newName, newVersion string
	if err := db.QueryRow(`SELECT algorithm_id, algorithm_name, algorithm_version
		FROM captures WHERE id = 'cap_new'`).
		Scan(&newAlgoID, &newName, &newVersion); err != nil {
		t.Fatalf("capture disappeared after algorithm uninstall: %v", err)
	}
	if newAlgoID.Valid {
		t.Errorf("expected NULL algorithm_id after uninstall, got %q", newAlgoID.String)
	}
	if newName != "Intrusion" || newVersion != "3.2.1" {
		t.Errorf("algorithm snapshot lost: name=%q version=%q", newName, newVersion)
	}

	// 6. A nonexistent algorithm is still rejected: the column is a real FK.
	if _, err := db.Exec(`INSERT INTO captures
		(id, camera_id, algorithm_id, target_type, pts, captured_at, created_at)
		VALUES ('cap_bogus', 'cam_c', 'no_such_algo', 'person', 3,
		        CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Fatal("nonexistent algorithm_id must still violate the foreign key")
	}
}

// TestMigration000017_PurgeNTPHeartbeat pins the cleanup of NTP heartbeat rows.
//
// Before this migration the systemtime worker wrote one `time.ntp_sync` audit
// record per successful probe, and it probes every sync interval (default 900s).
// At 96 rows/day against a 5000-row FIFO table, roughly 52 days of uptime would
// prune every operator-facing record out of the audit trail.
//
// The assertion that matters is the attribution split: only system-attributed
// rows are noise. A user pressing "sync now" also produces `time.ntp_sync`, and
// that is evidence of a human action which must survive.
func TestMigration000017_PurgeNTPHeartbeat(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test_migrate_17.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Schema to 16, then seed both kinds of time.ntp_sync plus a bystander.
	if err := migrator.Migrate(16); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(16): %v", err)
	}
	seeds := []struct {
		id       int
		action   string
		username string
		ip       string
	}{
		{id: 1, action: "time.ntp_sync", username: "system", ip: ""},               // background heartbeat
		{id: 2, action: "time.ntp_sync", username: "system", ip: ""},               // background heartbeat
		{id: 3, action: "time.ntp_sync", username: "anonymous", ip: "192.168.1.9"}, // user pressed sync
		{id: 4, action: "time.ntp_sync", username: "admin", ip: "192.168.1.10"},    // authenticated user sync
		{id: 5, action: "camera.create", username: "admin", ip: "192.168.1.10"},    // must survive
		{id: 6, action: "time.clock_step", username: "system", ip: ""},             // new-style event, must survive
	}
	for _, s := range seeds {
		if _, err := db.Exec(
			`INSERT INTO audit_logs (id, action, username, ip, target, detail, status)
			 VALUES (?, ?, ?, ?, 'system_time', '', 'success')`,
			s.id,
			s.action,
			s.username,
			s.ip,
		); err != nil {
			t.Fatalf("seed audit log %d: %v", s.id, err)
		}
	}

	// 2. Apply migration 17.
	if err := migrator.Migrate(17); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(17): %v", err)
	}

	// 3. Only the system-attributed heartbeats are gone.
	remaining := map[int]bool{}
	rows, err := db.Query(`SELECT id FROM audit_logs`)
	if err != nil {
		t.Fatalf("query surviving audit logs: %v", err)
	}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan surviving id: %v", err)
		}
		remaining[id] = true
	}
	rows.Close()

	for _, id := range []int{1, 2} {
		if remaining[id] {
			t.Errorf("heartbeat row %d must be purged", id)
		}
	}
	for _, id := range []int{3, 4, 5, 6} {
		if !remaining[id] {
			t.Errorf("row %d must survive: only system-attributed heartbeats are noise", id)
		}
	}

	// 4. Rollback is a deliberate no-op on data: purged rows cannot be
	//    reconstructed without fabricating audit evidence.
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id IN (1, 2)`).Scan(&count); err != nil {
		t.Fatalf("count purged rows after rollback: %v", err)
	}
	if count != 0 {
		t.Errorf("down migration must not resurrect purged rows, got %d", count)
	}
}

func TestSQLiteDSNCarriesPerformancePragmas(t *testing.T) {
	dsn, err := sqliteDSN(t.TempDir())
	if err != nil {
		t.Fatalf("sqliteDSN: %v", err)
	}

	separator := strings.IndexByte(dsn, '?')
	if separator < 0 || separator == len(dsn)-1 {
		t.Fatalf("sqliteDSN(%q) must carry query parameters", dsn)
	}
	params, err := url.ParseQuery(dsn[separator+1:])
	if err != nil {
		t.Fatalf("parse DSN query %q: %v", dsn, err)
	}

	cases := map[string]string{
		"_busy_timeout": "5000",
		"_foreign_keys": "on",
		"_journal_mode": "WAL",
		// WAL 下 synchronous 默认为 FULL，会让每次提交都 fsync；
		// NORMAL 是写入吞吐的关键配置，缺失即为性能回归。
		"_synchronous": "NORMAL",
		"_cache_size":  "-32768",
	}
	for key, want := range cases {
		if got := params.Get(key); got != want {
			t.Errorf(
				"DSN %s = %q, want %q (full DSN: %s)",
				key,
				got,
				want,
				dsn,
			)
		}
	}
}

func TestOpenAndMigrateAppliesConnectionPragmas(t *testing.T) {
	store := New(t.TempDir(), zap.NewNop())
	ctx := context.Background()
	if err := store.OpenAndMigrate(ctx); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	sqlDB, err := store.DB().DB()
	if err != nil {
		t.Fatalf("get SQL connection pool: %v", err)
	}

	// 驱动会静默忽略不认识的 DSN 参数；只有读回 PRAGMA 才能证明配置生效。
	var journalMode string
	if err := sqlDB.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Errorf("PRAGMA journal_mode = %q, want \"wal\"", journalMode)
	}

	// synchronous: 0=OFF, 1=NORMAL, 2=FULL, 3=EXTRA
	var synchronous int
	if err := sqlDB.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if synchronous != 1 {
		t.Errorf("PRAGMA synchronous = %d, want 1 (NORMAL)", synchronous)
	}

	var cacheSize int
	if err := sqlDB.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cacheSize); err != nil {
		t.Fatalf("PRAGMA cache_size: %v", err)
	}
	if cacheSize != -sqlitePageCacheKiB {
		t.Errorf("PRAGMA cache_size = %d, want %d", cacheSize, -sqlitePageCacheKiB)
	}

	var foreignKeys int
	if err := sqlDB.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Errorf("PRAGMA foreign_keys = %d, want 1", foreignKeys)
	}
}

// TestGB28181MigrationUpAndDownSymmetry pins migration 20: the singleton config
// row, the device allowlist and the channel list must appear, enforce their
// documented constraints, and disappear cleanly on rollback.
func TestGB28181MigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_gb28181.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create source driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	if err := migrator.Migrate(20); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(20): %v", err)
	}

	tableExists := func(name string) bool {
		t.Helper()
		var count int
		query := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?"
		if err := db.QueryRow(query, name).Scan(&count); err != nil {
			t.Fatalf("query table %s: %v", name, err)
		}
		return count == 1
	}
	for _, table := range []string{"gb28181_configs", "gb_devices", "gb_channels"} {
		if !tableExists(table) {
			t.Fatalf("expected table %s after Up", table)
		}
	}

	// The singleton row must exist and default to disabled: an enabled-by-default
	// config would make a fresh box try to bind SIP 5060 without an operator.
	var enabled, requireRegisteredDevice int
	var portMin, portMax int
	queryConfig := `SELECT enabled, rtp_port_min, rtp_port_max, require_registered_device
		FROM gb28181_configs WHERE id = 1`
	if err := db.QueryRow(queryConfig).Scan(
		&enabled,
		&portMin,
		&portMax,
		&requireRegisteredDevice,
	); err != nil {
		t.Fatalf("read singleton config: %v", err)
	}
	if enabled != 0 {
		t.Errorf("expected GB28181 to be disabled by default, got enabled=%d", enabled)
	}
	if portMin != 30000 || portMax != 30100 {
		t.Errorf("expected default port range 30000..30100, got %d..%d", portMin, portMax)
	}
	if requireRegisteredDevice != 1 {
		t.Errorf("expected registered-device enforcement by default, got %d", requireRegisteredDevice)
	}
	if _, err := db.Exec("INSERT INTO gb28181_configs (id, enabled) VALUES (2, 0)"); err == nil {
		t.Error("expected the singleton CHECK(id = 1) to reject a second row")
	}
	if _, err := db.Exec("UPDATE gb28181_configs SET security_profile = 'high' WHERE id = 1"); err == nil {
		t.Error("expected the security_profile CHECK to reject profiles above standard")
	}
	if _, err := db.Exec("UPDATE gb28181_configs SET require_registered_device = 0 WHERE id = 1"); err == nil {
		t.Error("expected the registered-device CHECK to reject disabling the allowlist")
	}

	// remote_addr must be nullable before the first REGISTER.
	if _, err := db.Exec(`INSERT INTO gb_devices
		(device_id, name, transport, remote_addr, expires_seconds, state, created_at, updated_at)
		VALUES ('34020000001320000001', '未注册设备', 'udp', NULL, 3600, 'offline',
		        CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("expected remote_addr to be nullable, got %v", err)
	}

	if _, err := db.Exec(`INSERT INTO gb_devices
		(device_id, name, transport, expires_seconds, state, created_at, updated_at)
		VALUES ('device-1', '无效编码', 'udp', 3600, 'offline', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Error("expected the device_id CHECK to require exactly 20 ASCII digits")
	}
	if _, err := db.Exec(`INSERT INTO gb_devices
		(device_id, name, transport, expires_seconds, state, created_at, updated_at)
		VALUES (NULL, '空编码', 'udp', 3600, 'offline', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Error("expected the device_id constraint to reject NULL")
	}
	// state and expires_seconds are constrained in the schema, not only in Go: the
	// table is the last line of defence for a state machine about to be added in S1.
	if _, err := db.Exec(`INSERT INTO gb_devices
		(device_id, name, transport, expires_seconds, state, created_at, updated_at)
		VALUES ('34020000001320000009', '未知状态', 'udp', 3600, 'unknown',
		        CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Error("expected the state CHECK to reject an unknown session state")
	}
	if _, err := db.Exec(`INSERT INTO gb_devices
		(device_id, name, transport, expires_seconds, state, created_at, updated_at)
		VALUES ('34020000001320000008', '过期时间过短', 'udp', 30, 'offline',
		        CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Error("expected the expires_seconds CHECK to reject a registration shorter than 60s")
	}

	// Deleting the device cascades to its channels.
	if _, err := db.Exec(`INSERT INTO gb_channels
		(device_id, channel_id, name, parental, created_at, updated_at)
		VALUES ('34020000001320000001', '34020000001320000011', '通道一', 0,
		        CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	if _, err := db.Exec("DELETE FROM gb_devices WHERE device_id = '34020000001320000001'"); err != nil {
		t.Fatalf("delete device: %v", err)
	}
	var channelCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM gb_channels").Scan(&channelCount); err != nil {
		t.Fatalf("count channels: %v", err)
	}
	if channelCount != 0 {
		t.Errorf("expected channels to cascade with their device, got %d rows", channelCount)
	}

	// Rollback must remove all three tables, child first.
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}
	for _, table := range []string{"gb28181_configs", "gb_devices", "gb_channels"} {
		if tableExists(table) {
			t.Fatalf("expected table %s to be dropped after Down", table)
		}
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}
	for _, table := range []string{"gb28181_configs", "gb_devices", "gb_channels"} {
		if !tableExists(table) {
			t.Fatalf("expected table %s after re-Up", table)
		}
	}
}

// TestSpatialCanvasTablesMigrationUpAndDownSymmetry pins migration 22:
// canvas_maps and camera_canvas_positions tables must appear, enforce constraints,
// and disappear cleanly on rollback.
func TestSpatialCanvasTablesMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_spatial.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// Apply migrations up to 22
	if err := migrator.Migrate(22); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(22): %v", err)
	}

	tableExists := func(name string) bool {
		var count int
		query := "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?"
		if err := db.QueryRow(query, name).Scan(&count); err != nil {
			t.Fatalf("query sqlite_master for %s: %v", name, err)
		}
		return count > 0
	}

	for _, table := range []string{"canvas_maps", "camera_canvas_positions"} {
		if !tableExists(table) {
			t.Fatalf("expected table %s to exist after Up", table)
		}
	}

	// Insert camera and map to test foreign keys and constraints
	if _, err := db.Exec(`INSERT INTO cameras (id, name, enabled) VALUES ('cam-1', '测试相机', 1)`); err != nil {
		t.Fatalf("insert camera: %v", err)
	}
	insertMap := `INSERT INTO canvas_maps (id, name, image_path, width, height)
		VALUES ('map-1', '主底图', 'maps/map1.png', 1920, 1080)`
	if _, err := db.Exec(insertMap); err != nil {
		t.Fatalf("insert map: %v", err)
	}
	insertPos := `INSERT INTO camera_canvas_positions (camera_id, map_id, x, y, angle)
		VALUES ('cam-1', 'map-1', 0.5, 0.5, 90.0)`
	if _, err := db.Exec(insertPos); err != nil {
		t.Fatalf("insert position: %v", err)
	}

	// Constraints check: x, y in [0.0, 1.0], angle in [0.0, 360.0]
	posOverflowX := `INSERT INTO camera_canvas_positions (camera_id, map_id, x, y, angle)
		VALUES ('cam-1', 'map-1', 1.5, 0.5, 90.0)`
	if _, err := db.Exec(posOverflowX); err == nil {
		t.Error("expected x > 1.0 to be rejected by CHECK constraint")
	}
	posUnderflowY := `INSERT INTO camera_canvas_positions (camera_id, map_id, x, y, angle)
		VALUES ('cam-1', 'map-1', 0.5, -0.1, 90.0)`
	if _, err := db.Exec(posUnderflowY); err == nil {
		t.Error("expected y < 0.0 to be rejected by CHECK constraint")
	}

	// Cascade delete check: deleting map cascades positions
	if _, err := db.Exec(`DELETE FROM canvas_maps WHERE id = 'map-1'`); err != nil {
		t.Fatalf("delete map: %v", err)
	}
	var posCount int
	posQuery := "SELECT COUNT(*) FROM camera_canvas_positions WHERE map_id = 'map-1'"
	if err := db.QueryRow(posQuery).Scan(&posCount); err != nil {
		t.Fatalf("count positions: %v", err)
	}
	if posCount != 0 {
		t.Errorf("expected positions to cascade with map, got %d rows", posCount)
	}

	// Rollback must remove both tables
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}
	for _, table := range []string{"camera_canvas_positions", "canvas_maps"} {
		if tableExists(table) {
			t.Fatalf("expected table %s to be dropped after Down", table)
		}
	}

	// Re-Up
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}
	for _, table := range []string{"canvas_maps", "camera_canvas_positions"} {
		if !tableExists(table) {
			t.Fatalf("expected table %s after re-Up", table)
		}
	}
}

// TestSupportsMotionGateMigrationUpAndDownSymmetry pins migration 23:
// supports_motion_gate column in algorithms table must appear, default to 1,
// and disappear cleanly on rollback.
func TestSupportsMotionGateMigrationUpAndDownSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_23.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("create sqlite3 driver: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("create iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("create migrator: %v", err)
	}
	defer migrator.Close()

	// 1. Run migrations up to 23
	if err := migrator.Migrate(23); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(23): %v", err)
	}

	hasColumn := func() bool {
		rows, err := db.Query("PRAGMA table_info(algorithms)")
		if err != nil {
			t.Fatalf("query table_info(algorithms): %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dfltValue sql.NullString
			if err := rows.Scan(
				&cid,
				&name,
				&ctype,
				&notnull,
				&dfltValue,
				&pk,
			); err != nil {
				t.Fatalf("scan pragma row: %v", err)
			}
			if name == "supports_motion_gate" {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate table_info: %v", err)
		}
		return false
	}

	if !hasColumn() {
		t.Fatalf("expected supports_motion_gate column in algorithms table after Up(23)")
	}

	// Default value check
	if _, err := db.Exec(`INSERT INTO algorithms (id, name, version, task_type, category, target_arch, target_device)
		VALUES ('test_algo', '测试算法', '1.0.0', 'detection', 'safety', 'x86_64', 'onnx')`); err != nil {
		t.Fatalf("insert algorithm: %v", err)
	}
	var supportsGate bool
	queryGate := "SELECT supports_motion_gate FROM algorithms WHERE id = 'test_algo'"
	if err := db.QueryRow(queryGate).Scan(&supportsGate); err != nil {
		t.Fatalf("query supports_motion_gate: %v", err)
	}
	if !supportsGate {
		t.Errorf("expected supports_motion_gate to default to true, got %v", supportsGate)
	}

	// 2. Rollback migration 23 (Down step 1)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("migrator Steps(-1): %v", err)
	}
	if hasColumn() {
		t.Fatalf("expected supports_motion_gate column to be dropped after Steps(-1)")
	}

	// 3. Re-apply migration 23 (Up step 1)
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("migrator Steps(1): %v", err)
	}
	if !hasColumn() {
		t.Fatalf("expected supports_motion_gate column after re-Up(1)")
	}
}

// TestPersonSourceAndAPITokensMigrationSymmetry pins migrations 27 and 28:
// adding source/source_name to persons and creating api_tokens table.
func TestPersonSourceAndAPITokensMigrationSymmetry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "symmetry_27_28.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			t.Errorf("db.Close: %v", closeErr)
		}
	})

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})

	// 1. Run migrations through 29 (29 is rolled back first below)
	if err := migrator.Migrate(29); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(29): %v", err)
	}

	// Verify persons source columns and defaults
	if _, err := db.Exec(`INSERT INTO persons (id, name, created_at, updated_at)
		VALUES ('p_test', '测试人员', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatalf("insert person: %v", err)
	}
	var src, srcName string
	if err := db.QueryRow("SELECT source, source_name FROM persons WHERE id = 'p_test'").Scan(&src, &srcName); err != nil {
		t.Fatalf("query person source: %v", err)
	}
	if src != "LOCAL" {
		t.Errorf("expected source to default to 'LOCAL', got %q", src)
	}
	if srcName != "" {
		t.Errorf("expected source_name to default to '', got %q", srcName)
	}

	// Verify api_tokens table and unique constraints
	if _, err := db.Exec(`INSERT INTO api_tokens (id, name, token_hash, masked_key)
		VALUES ('tok_1', 'platform-token', 'hash1', 'sk-123...456')`); err != nil {
		t.Fatalf("insert api_token: %v", err)
	}
	// Duplicate name should fail
	if _, err := db.Exec(`INSERT INTO api_tokens (id, name, token_hash, masked_key)
		VALUES ('tok_2', 'platform-token', 'hash2', 'sk-789...012')`); err == nil {
		t.Fatalf("expected duplicate api_token name to violate unique constraint")
	}

	// 2. Rollback migration 29 (pending_snapshot_deletes) first so the
	// 27/28 symmetry assertions below keep targeting the intended versions.
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 29: %v", err)
	}
	var count int
	queryPending := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='pending_snapshot_deletes'"
	if err := db.QueryRow(queryPending).Scan(&count); err != nil {
		t.Fatalf("check pending_snapshot_deletes dropped: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected pending_snapshot_deletes table to be dropped after rollback")
	}

	// 3. Rollback migration 28 (api_tokens)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 28: %v", err)
	}
	queryTokens := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='api_tokens'"
	if err := db.QueryRow(queryTokens).Scan(&count); err != nil {
		t.Fatalf("check api_tokens dropped: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected api_tokens table to be dropped after rollback")
	}

	// 4. Rollback migration 27 (persons columns)
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 27: %v", err)
	}
	if err := db.QueryRow("SELECT source FROM persons WHERE id = 'p_test'").Scan(&src); err == nil {
		t.Fatalf("expected source column to be dropped after rollback of 27")
	}

	// 5. Re-apply 27, 28 and 29
	if err := migrator.Steps(3); err != nil {
		t.Fatalf("re-apply 27, 28 & 29: %v", err)
	}
	if err := db.QueryRow(queryTokens).Scan(&count); err != nil || count == 0 {
		t.Fatalf("expected api_tokens table after re-Up")
	}
}

// TestAlertDestinationsMigrationSymmetry pins migration 30.
func TestAlertDestinationsMigrationSymmetry(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "migration_symmetry_30.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})

	// 1. Run migrations through 30
	if err := migrator.Migrate(30); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(30): %v", err)
	}

	insertDest := `INSERT INTO alert_destinations (
		id, name, channel_type, enabled, image_mode,
		config_json, filter_json, secret_ciphertext, created_at, updated_at
	) VALUES (
		'dest_1', 'webhook_test', 'webhook', 1, 'url',
		'{}', '{}', X'010203', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
	)`
	if _, err := db.Exec(insertDest); err != nil {
		t.Fatalf("insert alert_destination: %v", err)
	}

	// Duplicate name must violate UNIQUE constraint
	insertDup := `INSERT INTO alert_destinations (
		id, name, channel_type, enabled, image_mode,
		config_json, filter_json, secret_ciphertext, created_at, updated_at
	) VALUES (
		'dest_2', 'webhook_test', 'webhook', 1, 'url',
		'{}', '{}', X'010203', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
	)`
	if _, err := db.Exec(insertDup); err == nil {
		t.Fatalf("expected duplicate name to violate unique constraint")
	}

	// 2. Rollback migration 30
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 30: %v", err)
	}
	var count int
	queryDest := "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='alert_destinations'"
	if err := db.QueryRow(queryDest).Scan(&count); err != nil {
		t.Fatalf("check alert_destinations dropped: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected alert_destinations table to be dropped after rollback")
	}

	// 3. Re-apply 30
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 30: %v", err)
	}
	if err := db.QueryRow(queryDest).Scan(&count); err != nil || count == 0 {
		t.Fatalf("expected alert_destinations table after re-Up")
	}
}

// TestSystemSettingsMigrationSymmetry pins migration 31: the singleton
// system_settings row that carries the host device identity.
func TestSystemSettingsMigrationSymmetry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "migration_symmetry_31.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	defer db.Close()

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})

	if err := migrator.Migrate(31); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(31): %v", err)
	}

	// The seed row must exist with an empty id and the auto flag set.
	var deviceID string
	var auto bool
	if err := db.QueryRow(`SELECT device_id, device_id_auto FROM system_settings WHERE id = 1`).
		Scan(&deviceID, &auto); err != nil {
		t.Fatalf("select seeded row: %v", err)
	}
	if deviceID != "" || !auto {
		t.Fatalf("unexpected seed values: device_id=%q auto=%v", deviceID, auto)
	}

	// The CHECK constraint is what keeps this a singleton table.
	if _, err := db.Exec(`INSERT INTO system_settings (id, device_id) VALUES (2, 'second')`); err == nil {
		t.Fatal("expected id != 1 to violate the singleton CHECK constraint")
	}

	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 31: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='system_settings'`).
		Scan(&count); err != nil {
		t.Fatalf("check system_settings dropped: %v", err)
	}
	if count != 0 {
		t.Fatal("expected system_settings table to be dropped after rollback")
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 31: %v", err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM system_settings`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected exactly one seeded row after re-Up, got %d (err %v)", count, err)
	}
}

// TestMigration000035_AlertDestinationCapabilitiesSymmetry pins migration 35:
// existing alert_destinations rows acquire events_enabled=true and
// heartbeat_enabled=false, and down/up steps round-trip cleanly.
func TestMigration000035_AlertDestinationCapabilitiesSymmetry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "migration_symmetry_35.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			t.Errorf("db.Close: %v", closeErr)
		}
	})

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})

	// 1. Migrate to 34 and insert a legacy destination row before 35 runs.
	if err := migrator.Migrate(34); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(34): %v", err)
	}
	legacyInsertSQL := `
		INSERT INTO alert_destinations (id, name, channel_type, enabled, image_mode, config_json, filter_json)
		VALUES ('legacy_dest', 'Legacy Webhook', 'webhook', 1, 'url', '{}', '{}')`
	if _, err := db.Exec(legacyInsertSQL); err != nil {
		t.Fatalf("insert legacy alert_destination: %v", err)
	}

	// 2. Apply migration 35 and verify legacy defaults.
	if err := migrator.Migrate(35); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(35): %v", err)
	}

	var eventsEnabled, heartbeatEnabled bool
	if err := db.QueryRow(
		`SELECT events_enabled, heartbeat_enabled FROM alert_destinations WHERE id = 'legacy_dest'`,
	).Scan(&eventsEnabled, &heartbeatEnabled); err != nil {
		t.Fatalf("select legacy row after 35: %v", err)
	}
	if !eventsEnabled || heartbeatEnabled {
		t.Fatalf(
			"legacy row defaults: events_enabled=%v heartbeat_enabled=%v, want true/false",
			eventsEnabled,
			heartbeatEnabled,
		)
	}

	// 3. Rollback 35 and confirm both columns are gone while legacy row survives.
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 35: %v", err)
	}
	rows, err := db.Query("PRAGMA table_info(alert_destinations)")
	if err != nil {
		t.Fatalf("pragma table_info: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(
			&cid,
			&name,
			&ctype,
			&notnull,
			&dflt,
			&pk,
		); err != nil {
			t.Fatalf("scan pragma: %v", err)
		}
		if name == "events_enabled" || name == "heartbeat_enabled" {
			t.Fatalf("column %q must be dropped after rollback 35", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate pragma: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close pragma rows: %v", err)
	}

	// 4. Re-apply 35 and verify columns return cleanly.
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 35: %v", err)
	}
	if err := db.QueryRow(
		`SELECT events_enabled, heartbeat_enabled FROM alert_destinations WHERE id = 'legacy_dest'`,
	).Scan(&eventsEnabled, &heartbeatEnabled); err != nil {
		t.Fatalf("select after re-Up(35): %v", err)
	}
	if !eventsEnabled || heartbeatEnabled {
		t.Fatalf(
			"after re-Up(35): events_enabled=%v heartbeat_enabled=%v, want true/false",
			eventsEnabled,
			heartbeatEnabled,
		)
	}
}

// TestMigration000039_EventClipsStorageStateSymmetry pins migration 39:
// existing event_clips/recognitions/captures/alarms/person_faces/canvas_maps rows
// receive storage_backend='local' (and upload_status='local' on event_clips),
// and down/up steps round-trip cleanly without losing existing rows.
func TestMigration000039_EventClipsStorageStateSymmetry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "migration_symmetry_39.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			t.Errorf("db.Close: %v", closeErr)
		}
	})

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})

	if err := migrator.Migrate(38); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(38): %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO event_clips (id, camera_id, path, codec, status, partial, started_at, duration_ms, size_bytes)
		VALUES ('clip_1', 'cam_1', 'recordings/cam_1/2026-11-22/evt-clip_1.mp4', 'h264', 'completed', 0, CURRENT_TIMESTAMP, 1000, 1234)
	`); err != nil {
		t.Fatalf("insert legacy clip: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO canvas_maps (id, name, image_path, width, height)
		VALUES ('map_1', 'Lobby', 'map_1.png', 1920, 1080)
	`); err != nil {
		t.Fatalf("insert legacy map: %v", err)
	}

	if err := migrator.Migrate(39); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(39): %v", err)
	}

	var backend, uploadStatus string
	if err := db.QueryRow(
		`SELECT storage_backend, upload_status FROM event_clips WHERE id = 'clip_1'`,
	).Scan(&backend, &uploadStatus); err != nil {
		t.Fatalf("select clip after 39: %v", err)
	}
	if backend != "local" || uploadStatus != "local" {
		t.Fatalf("clip defaults = (%q, %q), want (local, local)", backend, uploadStatus)
	}

	var mapBackend string
	if err := db.QueryRow(
		`SELECT storage_backend FROM canvas_maps WHERE id = 'map_1'`,
	).Scan(&mapBackend); err != nil {
		t.Fatalf("select map after 39: %v", err)
	}
	if mapBackend != "local" {
		t.Fatalf("map backend = %q, want local", mapBackend)
	}

	// Verify CHECK constraint rejects invalid upload_status.
	if _, err := db.Exec(`
		INSERT INTO event_clips (id, camera_id, path, codec, status, partial, started_at, duration_ms, size_bytes, upload_status)
		VALUES ('clip_bad', 'cam_1', 'recordings/cam_1/2026-11-22/evt-clip_bad.mp4', 'h264', 'completed', 0, CURRENT_TIMESTAMP, 1000, 1234, 'bogus')
	`); err == nil {
		t.Fatal("expected CHECK constraint to reject invalid upload_status")
	}

	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 39: %v", err)
	}
	if err := db.QueryRow(`SELECT storage_backend FROM event_clips WHERE id = 'clip_1'`).Scan(&backend); err == nil {
		t.Fatal("expected storage_backend to be dropped on rollback 39")
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 39: %v", err)
	}
	if err := db.QueryRow(
		`SELECT storage_backend, upload_status FROM event_clips WHERE id = 'clip_1'`,
	).Scan(&backend, &uploadStatus); err != nil {
		t.Fatalf("select clip after re-Up(39): %v", err)
	}
	if backend != "local" || uploadStatus != "local" {
		t.Fatalf("after re-Up(39): (%q, %q), want (local, local)", backend, uploadStatus)
	}
}

// TestMigration000040_AlertFilterEventTypeSymmetry pins migration 40: only the
// $.event_types array of alert_destinations.filter_json is rewritten to the v1
// short names, sibling arrays that happen to contain the same strings stay intact,
// and down/up round-trips back to the original values.
func TestMigration000040_AlertFilterEventTypeSymmetry(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "migration_symmetry_40.db")
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			t.Errorf("db.Close: %v", closeErr)
		}
	})

	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance(
		"iofs",
		srcDriver,
		"sqlite3",
		dbDriver,
	)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})

	if err := migrator.Migrate(39); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(39): %v", err)
	}

	const legacyFilter = `{"event_types":["alarm","face_recognition","plate_recognition"],` +
		`"algorithm_ids":["vehicle","face"],"camera_ids":["cam_1"]}`
	rows := []struct {
		id         string
		filter     string
		wantUp     string
		wantDownUp string
	}{
		{
			id:     "legacy",
			filter: legacyFilter,
			wantUp: `{"event_types":["alarm","face","vehicle"],` +
				`"algorithm_ids":["vehicle","face"],"camera_ids":["cam_1"]}`,
			wantDownUp: `{"event_types":["alarm","face","vehicle"],` +
				`"algorithm_ids":["vehicle","face"],"camera_ids":["cam_1"]}`,
		},
		{id: "empty", filter: `{}`, wantUp: `{}`, wantDownUp: `{}`},
		{
			id:         "alarm_only",
			filter:     `{"event_types":["alarm"]}`,
			wantUp:     `{"event_types":["alarm"]}`,
			wantDownUp: `{"event_types":["alarm"]}`,
		},
	}
	for _, row := range rows {
		if _, err := db.Exec(
			`INSERT INTO alert_destinations (id, name, channel_type, filter_json) VALUES (?, ?, 'webhook', ?)`,
			row.id,
			"dest_"+row.id,
			row.filter,
		); err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}

	readFilter := func(id string) string {
		t.Helper()
		var got string
		if err := db.QueryRow(`SELECT filter_json FROM alert_destinations WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("select %s: %v", id, err)
		}
		return got
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("apply 40: %v", err)
	}
	for _, row := range rows {
		if got := readFilter(row.id); got != row.wantUp {
			t.Fatalf("after Up(40) %s filter = %s, want %s", row.id, got, row.wantUp)
		}
	}

	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 40: %v", err)
	}
	if got := readFilter("legacy"); got != legacyFilter {
		t.Fatalf("after Down(40) legacy filter = %s, want %s", got, legacyFilter)
	}
	if got := readFilter("empty"); got != `{}` {
		t.Fatalf("after Down(40) empty filter = %s, want {}", got)
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 40: %v", err)
	}
	for _, row := range rows {
		if got := readFilter(row.id); got != row.wantDownUp {
			t.Fatalf("after re-Up(40) %s filter = %s, want %s", row.id, got, row.wantDownUp)
		}
	}
}

func openMigrationTestDB(t *testing.T, name string) (*sql.DB, *migrate.Migrate) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), name)
	dsn := fmt.Sprintf("%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite3: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			t.Errorf("db.Close: %v", closeErr)
		}
	})
	dbDriver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		t.Fatalf("sqlite3 instance: %v", err)
	}
	srcDriver, err := iofs.New(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("iofs driver: %v", err)
	}
	migrator, err := migrate.NewWithInstance("iofs", srcDriver, "sqlite3", dbDriver)
	if err != nil {
		t.Fatalf("migrator: %v", err)
	}
	t.Cleanup(func() {
		srcErr, dbErr := migrator.Close()
		if srcErr != nil {
			t.Errorf("migrator source close: %v", srcErr)
		}
		if dbErr != nil {
			t.Errorf("migrator db close: %v", dbErr)
		}
	})
	return db, migrator
}

func TestMigration000041_AnalysisTasksCameraFKSymmetry(t *testing.T) {
	db, migrator := openMigrationTestDB(t, "migration_symmetry_41.db")
	if err := migrator.Migrate(40); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(40): %v", err)
	}

	stmts := []string{
		`INSERT INTO cameras (id, name, enabled, revision) VALUES ('cam_live', 'Live Cam', 1, 1)`,
		`INSERT INTO algorithms (id, name, version, task_type, category, target_arch, target_device, compute_cost)
		 VALUES ('algo_1', 'Algo 1', '1.0.0', 'detection', 'general', 'x86_64', 'cpu', 10)`,
		`INSERT INTO analysis_tasks (id, camera_id, enabled, name, crop_json)
		 VALUES ('task_live', 'cam_live', 1, 'live-task', '{"x":0.1}')`,
		`INSERT INTO analysis_tasks (id, camera_id, enabled, name, crop_json)
		 VALUES ('task_orphan', 'cam_gone', 1, 'orphan-task', '{}')`,
		`INSERT INTO task_algorithms (id, task_id, algorithm_id, enabled, sample_fps, config_json, region_config_json, schedule_json, clip_config_json)
		 VALUES ('ta_live', 'task_live', 'algo_1', 1, 5, '{"a":1}', '{"r":2}', '{"s":3}', '{"c":4}')`,
		`INSERT INTO task_algorithms (id, task_id, algorithm_id, enabled, sample_fps, config_json, region_config_json, schedule_json, clip_config_json)
		 VALUES ('ta_orphan', 'task_orphan', 'algo_1', 1, 5, '{}', '{}', '{}', '{}')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed v40: %s: %v", stmt, err)
		}
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("apply 41: %v", err)
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM analysis_tasks`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("analysis_tasks count = (%d, %v), want (1, nil)", count, err)
	}
	var name, cropJSON string
	if err := db.QueryRow(`SELECT name, crop_json FROM analysis_tasks WHERE id = 'task_live'`).Scan(&name, &cropJSON); err != nil {
		t.Fatalf("query task_live: %v", err)
	}
	if name != "live-task" || cropJSON != `{"x":0.1}` {
		t.Fatalf("task_live columns lost: name=%q crop_json=%q", name, cropJSON)
	}

	var cfgJSON, regJSON, schedJSON, clipJSON string
	if err := db.QueryRow(`SELECT config_json, region_config_json, schedule_json, clip_config_json FROM task_algorithms WHERE id = 'ta_live'`).
		Scan(&cfgJSON, &regJSON, &schedJSON, &clipJSON); err != nil {
		t.Fatalf("query ta_live: %v", err)
	}
	if cfgJSON != `{"a":1}` || regJSON != `{"r":2}` || schedJSON != `{"s":3}` || clipJSON != `{"c":4}` {
		t.Fatalf("task_algorithms columns lost: %q %q %q %q", cfgJSON, regJSON, schedJSON, clipJSON)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_algorithms WHERE id = 'ta_orphan'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("orphan task_algorithms should be purged, got (%d, %v)", count, err)
	}

	// Foreign key enforcement blocks inserting a task for a nonexistent camera.
	if _, err := db.Exec(`INSERT INTO analysis_tasks (id, camera_id, enabled) VALUES ('task_bad', 'cam_missing', 1)`); err == nil {
		t.Fatal("expected FK violation inserting analysis_tasks for missing camera")
	}

	// Deleting a camera cascades to analysis_tasks and task_algorithms.
	if _, err := db.Exec(`INSERT INTO cameras (id, name, enabled, revision) VALUES ('cam_del', 'Del', 1, 1)`); err != nil {
		t.Fatalf("insert cam_del: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO analysis_tasks (id, camera_id, enabled) VALUES ('task_del', 'cam_del', 1)`); err != nil {
		t.Fatalf("insert task_del: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO task_algorithms (id, task_id, algorithm_id, enabled, sample_fps) VALUES ('ta_del', 'task_del', 'algo_1', 1, 5)`); err != nil {
		t.Fatalf("insert ta_del: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM cameras WHERE id = 'cam_del'`); err != nil {
		t.Fatalf("delete cam_del: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM analysis_tasks WHERE id = 'task_del'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected task_del cascaded on camera delete, got (%d, %v)", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_algorithms WHERE id = 'ta_del'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected ta_del cascaded on camera delete, got (%d, %v)", count, err)
	}

	// Down removes FK while preserving surviving rows.
	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 41: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_algorithms WHERE id = 'ta_live'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("ta_live must survive rollback 41, got (%d, %v)", count, err)
	}
	if _, err := db.Exec(`INSERT INTO analysis_tasks (id, camera_id, enabled) VALUES ('task_unconstrained', 'cam_absent', 1)`); err != nil {
		t.Fatalf("expected unconstrained insert after rollback 41: %v", err)
	}

	// Re-up restores FK and purges the newly inserted orphan row.
	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 41: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM analysis_tasks WHERE id = 'task_unconstrained'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected task_unconstrained purged on re-apply 41, got (%d, %v)", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM task_algorithms WHERE id = 'ta_live'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("ta_live must survive re-apply 41, got (%d, %v)", count, err)
	}
}

func TestMigration000042_PendingMediaDeletesSymmetry(t *testing.T) {
	db, migrator := openMigrationTestDB(t, "migration_symmetry_42.db")
	if err := migrator.Migrate(41); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrator Migrate(41): %v", err)
	}

	if _, err := db.Exec(`INSERT INTO pending_snapshot_deletes (id, queued_at) VALUES ('snap_1', '2026-12-01 00:00:00')`); err != nil {
		t.Fatalf("seed pending_snapshot_deletes: %v", err)
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("apply 42: %v", err)
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pending_snapshot_deletes'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("pending_snapshot_deletes should be dropped, got (%d, %v)", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pending_media_deletes WHERE kind='snapshot' AND id='snap_1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("snap_1 should be backfilled into pending_media_deletes, got (%d, %v)", count, err)
	}

	if _, err := db.Exec(`INSERT INTO pending_media_deletes (kind, id) VALUES ('alarm', 'alm_1'), ('clip', 'clip_1')`); err != nil {
		t.Fatalf("insert alarm/clip kinds: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO pending_media_deletes (kind, id) VALUES ('bogus', 'bad_1')`); err == nil {
		t.Fatal("expected CHECK constraint error for invalid kind")
	}

	if err := migrator.Steps(-1); err != nil {
		t.Fatalf("rollback 42: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pending_media_deletes'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("pending_media_deletes should be dropped after rollback, got (%d, %v)", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pending_snapshot_deletes WHERE id='snap_1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("snap_1 should be restored in pending_snapshot_deletes, got (%d, %v)", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pending_snapshot_deletes`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("only snapshot rows should be restored, got (%d, %v)", count, err)
	}

	if err := migrator.Steps(1); err != nil {
		t.Fatalf("re-apply 42: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pending_media_deletes WHERE kind='snapshot' AND id='snap_1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("snap_1 should be backfilled again after re-apply 42, got (%d, %v)", count, err)
	}
}
