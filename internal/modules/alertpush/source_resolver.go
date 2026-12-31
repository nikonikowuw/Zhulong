package alertpush

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// CameraSourceReader looks up a camera's display name for outgoing alert payloads.
type CameraSourceReader interface {
	GetCameraName(ctx context.Context, id string) (string, error)
}

// AlgorithmSourceReader looks up an algorithm's display name and version for outgoing alert payloads.
type AlgorithmSourceReader interface {
	GetAlgorithmMeta(ctx context.Context, id string) (name, version string, err error)
}

const (
	defaultSourceCacheTTL = 15 * time.Second
	maxSourceCacheEntries = 512
)

type cachedCameraSource struct {
	name      string
	expiresAt time.Time
}

type cachedAlgorithmSource struct {
	name      string
	version   string
	expiresAt time.Time
}

// CachingSourceResolver implements SourceResolver with a short bounded TTL cache so
// multi-destination fan-out does not repeat identical metadata lookups. Errors are
// never cached and degrade to empty names so an alert is never dropped over metadata.
type CachingSourceResolver struct {
	cameras    CameraSourceReader
	algorithms AlgorithmSourceReader
	logger     *zap.Logger

	cacheTTL time.Duration
	now      func() time.Time

	mu          sync.RWMutex
	cameraCache map[string]cachedCameraSource
	algoCache   map[string]cachedAlgorithmSource
}

// NewCachingSourceResolver constructs a SourceResolver backed by optional camera and
// algorithm readers. Passing nil for either reader degrades that metadata to empty fields.
func NewCachingSourceResolver(
	cameras CameraSourceReader,
	algorithms AlgorithmSourceReader,
	logger *zap.Logger,
) *CachingSourceResolver {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &CachingSourceResolver{
		cameras:     cameras,
		algorithms:  algorithms,
		logger:      logger.Named("alertpush.source"),
		cacheTTL:    defaultSourceCacheTTL,
		now:         time.Now,
		cameraCache: make(map[string]cachedCameraSource),
		algoCache:   make(map[string]cachedAlgorithmSource),
	}
}

func (r *CachingSourceResolver) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *CachingSourceResolver) ttl() time.Duration {
	if r.cacheTTL > 0 {
		return r.cacheTTL
	}
	return defaultSourceCacheTTL
}

// ResolveSource populates camera and algorithm metadata, degrading missing or failing lookups to empty names.
func (r *CachingSourceResolver) ResolveSource(
	ctx context.Context,
	cameraID, algorithmID string,
) SourceInfo {
	src := SourceInfo{
		Camera: &CameraSourceInfo{ID: cameraID},
	}
	if name, ok := r.resolveCameraName(ctx, strings.TrimSpace(cameraID)); ok {
		src.Camera.Name = name
	}

	algoID := strings.TrimSpace(algorithmID)
	if algoID == "" {
		return src
	}
	src.Algorithm = &AlgorithmSourceInfo{ID: algorithmID}
	if name, version, ok := r.resolveAlgorithmMeta(ctx, algoID); ok {
		src.Algorithm.Name = name
		src.Algorithm.Version = version
	}
	return src
}

func (r *CachingSourceResolver) resolveCameraName(ctx context.Context, cameraID string) (string, bool) {
	if r.cameras == nil || cameraID == "" {
		return "", false
	}
	now := r.currentTime()

	r.mu.RLock()
	if entry, ok := r.cameraCache[cameraID]; ok && now.Before(entry.expiresAt) {
		r.mu.RUnlock()
		return entry.name, entry.name != ""
	}
	r.mu.RUnlock()

	name, err := r.cameras.GetCameraName(ctx, cameraID)
	if err != nil {
		if r.logger != nil {
			r.logger.Debug("resolve alert camera name", zap.String("camera_id", cameraID), zap.Error(err))
		}
		return "", false
	}

	r.mu.Lock()
	if r.cameraCache == nil || len(r.cameraCache) >= maxSourceCacheEntries {
		r.cameraCache = make(map[string]cachedCameraSource)
	}
	r.cameraCache[cameraID] = cachedCameraSource{
		name:      name,
		expiresAt: now.Add(r.ttl()),
	}
	r.mu.Unlock()
	return name, name != ""
}

func (r *CachingSourceResolver) resolveAlgorithmMeta(
	ctx context.Context,
	algorithmID string,
) (string, string, bool) {
	if r.algorithms == nil || algorithmID == "" {
		return "", "", false
	}
	now := r.currentTime()

	r.mu.RLock()
	if entry, ok := r.algoCache[algorithmID]; ok && now.Before(entry.expiresAt) {
		r.mu.RUnlock()
		return entry.name, entry.version, true
	}
	r.mu.RUnlock()

	name, version, err := r.algorithms.GetAlgorithmMeta(ctx, algorithmID)
	if err != nil {
		if r.logger != nil {
			r.logger.Debug("resolve alert algorithm", zap.String("algorithm_id", algorithmID), zap.Error(err))
		}
		return "", "", false
	}

	r.mu.Lock()
	if r.algoCache == nil || len(r.algoCache) >= maxSourceCacheEntries {
		r.algoCache = make(map[string]cachedAlgorithmSource)
	}
	r.algoCache[algorithmID] = cachedAlgorithmSource{
		name:      name,
		version:   version,
		expiresAt: now.Add(r.ttl()),
	}
	r.mu.Unlock()
	return name, version, true
}
