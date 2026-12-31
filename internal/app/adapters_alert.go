package app

// Alert source metadata cache and signed gallery media adapters.

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/modules/alertpush"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// alertSourceCameraReader and alertSourceAlgorithmReader are the narrow read paths the
// alert source resolver needs; *camera.CameraService and *algorithm.Service satisfy them.
type alertSourceCameraReader interface {
	Get(ctx context.Context, id string) (*camera.CameraResponse, error)
}

type alertSourceAlgorithmReader interface {
	GetAlgorithm(ctx context.Context, id string) (*algorithm.Algorithm, error)
}

const (
	defaultAlertSourceCacheTTL = 15 * time.Second
	maxAlertSourceCacheEntries = 512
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

// alertSourceResolver implements alertpush.SourceResolver from camera and algorithm data.
// Successful lookups are cached with a short bounded TTL so multi-destination fan-out
// does not repeat identical SQLite queries; errors are never cached and degrade to empty names.
type alertSourceResolver struct {
	cameras    alertSourceCameraReader
	algorithms alertSourceAlgorithmReader
	logger     *zap.Logger

	cacheTTL time.Duration
	now      func() time.Time

	mu          sync.RWMutex
	cameraCache map[string]cachedCameraSource
	algoCache   map[string]cachedAlgorithmSource
}

func newAlertSourceResolver(
	cameras *camera.CameraService,
	algorithms *algorithm.Service,
	logger *zap.Logger,
) *alertSourceResolver {
	if logger == nil {
		logger = zap.NewNop()
	}
	r := &alertSourceResolver{
		logger:      logger.Named("alertpush.source"),
		cacheTTL:    defaultAlertSourceCacheTTL,
		now:         time.Now,
		cameraCache: make(map[string]cachedCameraSource),
		algoCache:   make(map[string]cachedAlgorithmSource),
	}
	// Assign only non-nil concrete pointers so a missing optional dependency stays a
	// true nil interface instead of a typed nil that would panic on call.
	if cameras != nil {
		r.cameras = cameras
	}
	if algorithms != nil {
		r.algorithms = algorithms
	}
	return r
}

func (r *alertSourceResolver) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *alertSourceResolver) ttl() time.Duration {
	if r.cacheTTL > 0 {
		return r.cacheTTL
	}
	return defaultAlertSourceCacheTTL
}

func (r *alertSourceResolver) ResolveSource(
	ctx context.Context,
	cameraID, algorithmID string,
) alertpush.SourceInfo {
	src := alertpush.SourceInfo{
		Camera: &alertpush.CameraSourceInfo{ID: cameraID},
	}
	if name, ok := r.resolveCameraName(ctx, strings.TrimSpace(cameraID)); ok {
		src.Camera.Name = name
	}

	algoID := strings.TrimSpace(algorithmID)
	if algoID == "" {
		return src
	}
	src.Algorithm = &alertpush.AlgorithmSourceInfo{ID: algorithmID}
	if name, version, ok := r.resolveAlgorithmMeta(ctx, algoID); ok {
		src.Algorithm.Name = name
		src.Algorithm.Version = version
	}
	return src
}

func (r *alertSourceResolver) resolveCameraName(ctx context.Context, cameraID string) (string, bool) {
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

	cam, err := r.cameras.Get(ctx, cameraID)
	if err != nil || cam == nil {
		if r.logger != nil {
			r.logger.Debug("resolve alert camera name", zap.String("camera_id", cameraID), zap.Error(err))
		}
		return "", false
	}

	r.mu.Lock()
	if r.cameraCache == nil || len(r.cameraCache) >= maxAlertSourceCacheEntries {
		r.cameraCache = make(map[string]cachedCameraSource)
	}
	r.cameraCache[cameraID] = cachedCameraSource{
		name:      cam.Name,
		expiresAt: now.Add(r.ttl()),
	}
	r.mu.Unlock()
	return cam.Name, cam.Name != ""
}

func (r *alertSourceResolver) resolveAlgorithmMeta(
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

	algo, err := r.algorithms.GetAlgorithm(ctx, algorithmID)
	if err != nil || algo == nil {
		if r.logger != nil {
			r.logger.Debug("resolve alert algorithm", zap.String("algorithm_id", algorithmID), zap.Error(err))
		}
		return "", "", false
	}

	r.mu.Lock()
	if r.algoCache == nil || len(r.algoCache) >= maxAlertSourceCacheEntries {
		r.algoCache = make(map[string]cachedAlgorithmSource)
	}
	r.algoCache[algorithmID] = cachedAlgorithmSource{
		name:      algo.Name,
		version:   algo.Version,
		expiresAt: now.Add(r.ttl()),
	}
	r.mu.Unlock()
	return algo.Name, algo.Version, true
}

var alertGalleryNamespaces = map[string]bool{
	filestore.NamespaceFaces: true,
}

const defaultGalleryPresignTTL = 10 * time.Minute

// alertGalleryMediaAdapter exposes read-only access strictly to single-level faces/<file>
// keys in filestore so alertpush can deliver face gallery reference images (multipart,
// base64, signed URL, and S3 presign redirect) without opening /media/content/* to faces/.
type alertGalleryMediaAdapter struct {
	store        filestore.Store
	deliveryMode mediafile.DeliveryModeProvider
	defaultTTL   time.Duration
}

func newAlertGalleryMediaAdapter(
	store filestore.Store,
	deliveryMode mediafile.DeliveryModeProvider,
	defaultTTL time.Duration,
) *alertGalleryMediaAdapter {
	if store == nil {
		return nil
	}
	if defaultTTL <= 0 {
		defaultTTL = defaultGalleryPresignTTL
	}
	return &alertGalleryMediaAdapter{
		store:        store,
		deliveryMode: deliveryMode,
		defaultTTL:   defaultTTL,
	}
}

func validateAlertGalleryKey(relPath string) (string, error) {
	cleanKey, err := filestore.ValidateKeyInNamespaces(relPath, alertGalleryNamespaces)
	if err != nil {
		return "", err
	}
	if strings.Count(cleanKey, "/") != 1 {
		return "", apperr.Invalid(
			"MEDIA_PATH_INVALID",
			"Gallery media path must be a single-level faces/<filename> key",
			filestore.ErrInvalidKey,
		)
	}
	return cleanKey, nil
}

func (a *alertGalleryMediaAdapter) OpenContent(
	ctx context.Context,
	relPath string,
) (io.ReadSeekCloser, filestore.ObjectInfo, error) {
	if a == nil || a.store == nil {
		return nil, filestore.ObjectInfo{}, apperr.Unavailable(
			"MEDIA_ROOT_UNAVAILABLE",
			"Gallery media store is not configured",
			filestore.ErrStoreUnavailable,
		)
	}
	cleanKey, err := validateAlertGalleryKey(relPath)
	if err != nil {
		return nil, filestore.ObjectInfo{}, err
	}
	rc, info, err := a.store.Open(ctx, cleanKey)
	if err != nil {
		if errors.Is(err, filestore.ErrStoreUnavailable) {
			return nil, filestore.ObjectInfo{}, apperr.Unavailable(
				"MEDIA_ROOT_UNAVAILABLE",
				"Gallery media store is unavailable",
				err,
			)
		}
		return nil, filestore.ObjectInfo{}, err
	}
	return rc, info, nil
}

func (a *alertGalleryMediaAdapter) PresignMediaURL(
	ctx context.Context,
	relPath string,
	ttl time.Duration,
) (string, bool, error) {
	if a == nil || a.store == nil || a.deliveryMode == nil {
		return "", false, nil
	}
	cleanKey, err := validateAlertGalleryKey(relPath)
	if err != nil {
		return "", false, err
	}
	if !strings.EqualFold(strings.TrimSpace(a.deliveryMode.DeliveryMode(ctx)), "redirect") {
		return "", false, nil
	}
	presigner, ok := a.store.(filestore.Presigner)
	if !ok {
		return "", false, nil
	}
	if capable, ok := a.store.(filestore.PresignCapable); ok && !capable.SupportsPresign() {
		return "", false, nil
	}
	if spoolCheck, ok := a.store.(interface {
		ExistsInSpool(context.Context, string) (bool, error)
	}); ok {
		if inSpool, spoolErr := spoolCheck.ExistsInSpool(ctx, cleanKey); spoolErr == nil && inSpool {
			return "", false, nil
		}
	}
	if primaryCheck, ok := a.store.(interface {
		ExistsInPrimary(context.Context, string) (bool, error)
	}); ok {
		inPrimary, primaryErr := primaryCheck.ExistsInPrimary(ctx, cleanKey)
		if primaryErr != nil {
			return "", false, primaryErr
		}
		if !inPrimary {
			return "", false, nil
		}
	}
	if ttl <= 0 || ttl > a.defaultTTL {
		ttl = a.defaultTTL
	}
	urlStr, err := presigner.PresignGet(ctx, cleanKey, ttl)
	if err != nil {
		if filestore.IsPresignUnsupported(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return urlStr, true, nil
}
