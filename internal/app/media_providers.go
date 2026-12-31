package app

import (
	"context"

	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// storageMediaRootProvider reads the active media root from storage config on
// every call so directory hot-switches take effect immediately.
type storageMediaRootProvider struct {
	service *storage.Service
}

func newStorageMediaRootProvider(service *storage.Service) mediafile.MediaRootProvider {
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

// storageDeliveryModeProvider reads the configured HTTP delivery mode ("proxy"
// or "redirect") from storage without caching stale config across hot updates.
type storageDeliveryModeProvider struct {
	service *storage.Service
}

func newStorageDeliveryModeProvider(service *storage.Service) mediafile.DeliveryModeProvider {
	return &storageDeliveryModeProvider{service: service}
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
