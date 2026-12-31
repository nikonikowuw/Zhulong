package auth

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
)

func setupTestDB(t *testing.T) *database.Store {
	t.Helper()
	store := database.New(t.TempDir(), zap.NewNop())
	if err := store.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database store: %v", err)
		}
	})
	return store
}

// userCount reports how many accounts are persisted, bypassing the store's
// single-user guard so tests can assert the invariant directly.
func userCount(store *database.Store) (int64, error) {
	var count int64
	err := store.SQLDB().QueryRow("SELECT COUNT(*) FROM users").Scan(&count)
	return count, err
}

func TestGORMUserStore_HasUserAndCreate(t *testing.T) {
	dbStore := setupTestDB(t)
	userStore := NewUserStore(dbStore)
	ctx := context.Background()

	hasUser, err := userStore.HasUser(ctx)
	if err != nil {
		t.Fatalf("HasUser initial: %v", err)
	}
	if hasUser {
		t.Fatal("expected no user in fresh database")
	}

	user := &User{
		Username:     "admin",
		PasswordHash: "hashed_secret",
	}
	if err := userStore.Create(ctx, user); err != nil {
		t.Fatalf("Create user: %v", err)
	}
	if user.ID == 0 {
		t.Fatal("expected user ID to be set after creation")
	}

	hasUser, err = userStore.HasUser(ctx)
	if err != nil {
		t.Fatalf("HasUser after create: %v", err)
	}
	if !hasUser {
		t.Fatal("expected user to exist after creation")
	}

	// Single-user constraint: creating a second user must fail with errUserAlreadyExists
	secondUser := &User{
		Username:     "second_admin",
		PasswordHash: "another_hash",
	}
	err = userStore.Create(ctx, secondUser)
	if !errors.Is(err, errUserAlreadyExists) {
		t.Fatalf("expected errUserAlreadyExists, got %v", err)
	}
}

func TestGORMUserStore_GetAndModify(t *testing.T) {
	dbStore := setupTestDB(t)
	userStore := NewUserStore(dbStore)
	ctx := context.Background()

	// Not found checks
	_, err := userStore.GetByUsername(ctx, "nonexistent")
	if !errors.Is(err, errUserNotFound) {
		t.Fatalf("expected errUserNotFound, got %v", err)
	}
	_, err = userStore.GetByID(ctx, 999)
	if !errors.Is(err, errUserNotFound) {
		t.Fatalf("expected errUserNotFound, got %v", err)
	}

	user := &User{
		Username:     "admin",
		PasswordHash: "old_hash",
	}
	if err := userStore.Create(ctx, user); err != nil {
		t.Fatalf("Create user: %v", err)
	}

	fetchedByName, err := userStore.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("GetByUsername: %v", err)
	}
	if fetchedByName.ID != user.ID || fetchedByName.PasswordHash != "old_hash" {
		t.Fatalf("unexpected fetched user: %+v", fetchedByName)
	}

	fetchedByID, err := userStore.GetByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if fetchedByID.Username != "admin" {
		t.Fatalf("unexpected username: %s", fetchedByID.Username)
	}
}

type mockNilDBProvider struct{}

func (mockNilDBProvider) SQLDB() *sql.DB { return nil }

func TestGORMUserStore_UnreadyDatabase(t *testing.T) {
	ctx := context.Background()

	for name, store := range map[string]UserStore{
		"unready": NewUserStore(mockNilDBProvider{}),
		"nil":     NewUserStore(nil),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := store.HasUser(ctx); !errors.Is(err, database.ErrClosed) {
				t.Errorf("%s: expected database.ErrClosed on HasUser, got %v", name, err)
			}
			if _, err := store.GetByUsername(ctx, "admin"); !errors.Is(err, database.ErrClosed) {
				t.Errorf("%s: expected database.ErrClosed on GetByUsername, got %v", name, err)
			}
			if _, err := store.GetByID(ctx, 1); !errors.Is(err, database.ErrClosed) {
				t.Errorf("%s: expected database.ErrClosed on GetByID, got %v", name, err)
			}
			if err := store.Create(ctx, &User{Username: "test"}); !errors.Is(err, database.ErrClosed) {
				t.Errorf("%s: expected database.ErrClosed on Create, got %v", name, err)
			}
		})
	}
}
