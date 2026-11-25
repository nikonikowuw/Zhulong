package mediafile

import (
	"context"

	"github.com/nikonikowuw/Zhulong/internal/apperr"
	"github.com/nikonikowuw/Zhulong/internal/filestore"
	"github.com/nikonikowuw/Zhulong/internal/storage"
)

// storageMediaRootProvider reads the active media root from the storage
// configuration, which is the single source of truth for the path.
//
// It deliberately reads the persisted configuration on every call rather than
// caching: storage.Service.UpdateConfig hot-switches the directory, and a cache
// here would make consumers pin themselves to the previous disk after an
// operator changed the path.
type storageMediaRootProvider struct {
	service *storage.Service
}

// NewMediaRootProvider adapts the storage service to the MediaRootProvider contract.
func NewMediaRootProvider(service *storage.Service) MediaRootProvider {
	return &storageMediaRootProvider{service: service}
}

func (p *storageMediaRootProvider) MediaRoot(ctx context.Context) (string, error) {
	if p == nil || p.service == nil {
		return "", apperr.Unavailable(
			"MEDIA_ROOT_UNAVAILABLE",
			"Media root is not configured",
			filestore.ErrStoreUnavailable,
		)
	}
	cfg, err := p.service.GetConfig(ctx)
	if err != nil {
		return "", err
	}
	if cfg == nil {
		return "", apperr.Unavailable(
			"MEDIA_ROOT_UNAVAILABLE",
			"Media root is not configured",
			filestore.ErrStoreUnavailable,
		)
	}
	return cfg.MediaDirectory, nil
}

// NewDeliveryModeProvider reads the configured HTTP delivery mode ("proxy" or "redirect")
// from storage.Service without caching stale config across hot updates.
func NewDeliveryModeProvider(service *storage.Service) DeliveryModeProvider {
	return &storageDeliveryModeProvider{service: service}
}

type storageDeliveryModeProvider struct {
	service *storage.Service
}

func (p *storageDeliveryModeProvider) DeliveryMode(ctx context.Context) string {
	if p == nil || p.service == nil {
		return storage.DeliveryModeProxy
	}
	cfg, err := p.service.GetConfig(ctx)
	if err != nil || cfg == nil || cfg.Backend != storage.BackendS3 || cfg.DeliveryMode == "" {
		return storage.DeliveryModeProxy
	}
	return cfg.DeliveryMode
}
