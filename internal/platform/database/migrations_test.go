package database

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

var migrationNamePattern = regexp.MustCompile(`^(\d{6})_(.+)\.sql$`)

// TestMigrationFilesAreUniqueAndHaveGooseDirectives 钉死迁移目录的结构性约定：
//
//  1. 文件名必须是 6 位补零的 NNNNNN_name.sql，保证目录遍历顺序等于版本序；
//  2. 版本号唯一；
//  3. 每个文件恰包含一个 `-- +goose Up` 与一个 `-- +goose Down`，且 Up 在 Down 之前。
//
// 版本号**不要求连续**：仓库里存在 000026 空洞。
func TestMigrationFilesAreUniqueAndHaveGooseDirectives(t *testing.T) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}

	owner := make(map[string]string)
	count := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		count++
		match := migrationNamePattern.FindStringSubmatch(entry.Name())
		if match == nil {
			t.Fatalf("unexpected migration filename %q (want NNNNNN_name.sql)", entry.Name())
		}
		version := match[1]
		if other, exists := owner[version]; exists {
			t.Fatalf("migration version %s is used by both %q and %q", version, other, entry.Name())
		}
		owner[version] = entry.Name()

		data, err := fs.ReadFile(migrationFiles, "migrations/"+entry.Name())
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		content := string(data)
		upCount := strings.Count(content, "-- +goose Up")
		downCount := strings.Count(content, "-- +goose Down")
		if upCount != 1 || downCount != 1 {
			t.Fatalf("migration %s must contain exactly one Up and one Down directive (up=%d down=%d)",
				entry.Name(), upCount, downCount)
		}
		if strings.Index(content, "-- +goose Up") >= strings.Index(content, "-- +goose Down") {
			t.Fatalf("migration %s must place '-- +goose Up' before '-- +goose Down'", entry.Name())
		}
	}

	if count == 0 {
		t.Fatal("no migrations found")
	}
}
