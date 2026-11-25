package mediafile

import (
	"context"
	"errors"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/apperr"
	"github.com/nikonikowuw/Zhulong/internal/filestore"
	"github.com/nikonikowuw/Zhulong/internal/storage"
)

// stubStorageRepo is a minimal storage.Repository used to drive the provider
// without a database.
type stubStorageRepo struct {
	cfg *storage.StorageConfig
	err error
}

func (r *stubStorageRepo) GetConfig(context.Context) (*storage.StorageConfig, error) {
	return r.cfg, r.err
}

func (r *stubStorageRepo) UpdateConfig(context.Context, storage.StorageConfig) (*storage.StorageConfig, error) {
	return nil, errors.New("not implemented")
}

func newStubStorageService(t *testing.T, repo storage.Repository) *storage.Service {
	t.Helper()
	return storage.NewService(storage.ServiceDeps{Repo: repo})
}

func TestProviderMediaRootNilProvider(t *testing.T) {
	var provider MediaRootProvider = (*storageMediaRootProvider)(nil)

	root, err := provider.MediaRoot(context.Background())
	if root != "" {
		t.Fatalf("expected empty root, got %q", root)
	}
	assertUnavailableMediaRoot(t, err)
}

func TestProviderMediaRootNilStorageService(t *testing.T) {
	provider := NewMediaRootProvider(nil)

	root, err := provider.MediaRoot(context.Background())
	if root != "" {
		t.Fatalf("expected empty root, got %q", root)
	}
	assertUnavailableMediaRoot(t, err)
}

func TestProviderMediaRootGetConfigFailure(t *testing.T) {
	// A service built without a repository has no database provider, so
	// GetConfig fails; the provider must propagate the failure rather than
	// pretending a root exists.
	provider := NewMediaRootProvider(storage.NewService(storage.ServiceDeps{}))

	root, err := provider.MediaRoot(context.Background())
	if root != "" {
		t.Fatalf("expected empty root, got %q", root)
	}
	if err == nil {
		t.Fatal("expected GetConfig failure to propagate")
	}
	var appErr *apperr.Error
	if errors.As(err, &appErr) && appErr.Code == "MEDIA_ROOT_UNAVAILABLE" {
		t.Fatalf("GetConfig failure must not be reported as MEDIA_ROOT_UNAVAILABLE: %v", err)
	}
}

func TestProviderMediaRootNilConfig(t *testing.T) {
	provider := NewMediaRootProvider(newStubStorageService(t, &stubStorageRepo{}))

	root, err := provider.MediaRoot(context.Background())
	if root != "" {
		t.Fatalf("expected empty root, got %q", root)
	}
	assertUnavailableMediaRoot(t, err)
}

func TestProviderMediaRootReadsConfigEveryCall(t *testing.T) {
	repo := &stubStorageRepo{cfg: &storage.StorageConfig{MediaDirectory: "/mnt/media"}}
	provider := NewMediaRootProvider(newStubStorageService(t, repo))

	root, err := provider.MediaRoot(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if root != "/mnt/media" {
		t.Fatalf("expected configured root, got %q", root)
	}

	// Hot update: a cache would keep serving the previous disk.
	repo.cfg = &storage.StorageConfig{MediaDirectory: "/mnt/media2"}

	root, err = provider.MediaRoot(context.Background())
	if err != nil {
		t.Fatalf("unexpected error after config update: %v", err)
	}
	if root != "/mnt/media2" {
		t.Fatalf("expected updated root, got %q", root)
	}
}

func TestProviderDeliveryModeFallsBackToProxy(t *testing.T) {
	cases := []struct {
		name     string
		provider func(t *testing.T) DeliveryModeProvider
	}{
		{
			name: "nil receiver",
			provider: func(*testing.T) DeliveryModeProvider {
				return (*storageDeliveryModeProvider)(nil)
			},
		},
		{
			name: "nil storage service",
			provider: func(*testing.T) DeliveryModeProvider {
				return NewDeliveryModeProvider(nil)
			},
		},
		{
			name: "config lookup failure",
			provider: func(*testing.T) DeliveryModeProvider {
				return NewDeliveryModeProvider(storage.NewService(storage.ServiceDeps{}))
			},
		},
		{
			name: "nil config",
			provider: func(t *testing.T) DeliveryModeProvider {
				return NewDeliveryModeProvider(newStubStorageService(t, &stubStorageRepo{}))
			},
		},
		{
			name: "local backend ignores redirect",
			provider: func(t *testing.T) DeliveryModeProvider {
				return NewDeliveryModeProvider(newStubStorageService(t, &stubStorageRepo{cfg: &storage.StorageConfig{
					Backend:      storage.BackendLocal,
					DeliveryMode: storage.DeliveryModeRedirect,
				}}))
			},
		},
		{
			name: "s3 backend with empty mode",
			provider: func(t *testing.T) DeliveryModeProvider {
				return NewDeliveryModeProvider(newStubStorageService(t, &stubStorageRepo{cfg: &storage.StorageConfig{
					Backend: storage.BackendS3,
				}}))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.provider(t).DeliveryMode(context.Background()); got != storage.DeliveryModeProxy {
				t.Fatalf("expected proxy, got %q", got)
			}
		})
	}
}

func TestProviderDeliveryModeS3Redirect(t *testing.T) {
	provider := NewDeliveryModeProvider(newStubStorageService(t, &stubStorageRepo{cfg: &storage.StorageConfig{
		Backend:      storage.BackendS3,
		DeliveryMode: storage.DeliveryModeRedirect,
	}}))

	if got := provider.DeliveryMode(context.Background()); got != storage.DeliveryModeRedirect {
		t.Fatalf("expected redirect, got %q", got)
	}
}

func assertUnavailableMediaRoot(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *apperr.Error, got %T: %v", err, err)
	}
	if appErr.Code != "MEDIA_ROOT_UNAVAILABLE" {
		t.Fatalf("expected code MEDIA_ROOT_UNAVAILABLE, got %q", appErr.Code)
	}
	if appErr.Kind != apperr.KindUnavailable {
		t.Fatalf("expected KindUnavailable, got %v", appErr.Kind)
	}
	if !errors.Is(err, filestore.ErrStoreUnavailable) {
		t.Fatalf("expected errors.Is(err, filestore.ErrStoreUnavailable), got %v", err)
	}
}
