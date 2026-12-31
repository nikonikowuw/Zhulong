package task

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/nikonikowuw/Zhulong/internal/modules/task/schedule"
)

// AIStreamHub is the narrow consumer-side interface that BrokerSubscriptionResolver
// uses to resolve FrameBroker paths, manage subscriptions, and set publish rates.
// *camera.StreamHub satisfies this interface directly.
type AIStreamHub interface {
	ResolveAIStreamID(ctx context.Context, cameraID string) (uint64, error)
	ResolveAIStreamBrokerPath(ctx context.Context, cameraID string) (string, error)
	ReleaseUnsubscribedAIStream(cameraID string)
	AICameraIDs() []string
	AttachAIStreamSubscriber(cameraID, subscriberID string)
	ReleaseAIStreamSubscriber(cameraID, subscriberID string)
	SetAIPublishRate(ctx context.Context, cameraID string, fps uint32) error
}

// CropRefresher refreshes the AI analysis crop view for a camera after task changes.
// *camera.StreamHub satisfies this interface directly.
type CropRefresher interface {
	RefreshTaskCrop(ctx context.Context, cameraID string)
}

// BrokerSubscriptionResolver synchronizes algorithm runner FrameBroker subscriptions,
// per-stream task configs, region snapshots, and cross-package publish rates from task state.
type BrokerSubscriptionResolver struct {
	store     *Store
	streamHub AIStreamHub
	logger    *zap.Logger
}

// NewBrokerSubscriptionResolver creates a resolver coordinating task state with an AIStreamHub.
func NewBrokerSubscriptionResolver(
	store *Store,
	streamHub AIStreamHub,
	logger *zap.Logger,
) *BrokerSubscriptionResolver {
	return &BrokerSubscriptionResolver{
		store:     store,
		streamHub: streamHub,
		logger:    logger,
	}
}

func (r *BrokerSubscriptionResolver) log() *zap.Logger {
	if r.logger == nil {
		return zap.NewNop()
	}
	return r.logger
}

// TaskConfigsFor resolves per-stream algorithm configs (stream_id -> config_json)
// for enabled, currently scheduled tasks.
func (r *BrokerSubscriptionResolver) TaskConfigsFor(
	ctx context.Context,
	algorithmID string,
) (map[uint64]string, error) {
	return r.taskConfigsFor(ctx, algorithmID, false)
}

// TaskRegionsFor resolves the full-frame region snapshot independently of plugin parameters.
func (r *BrokerSubscriptionResolver) TaskRegionsFor(
	ctx context.Context,
	algorithmID string,
) (map[uint64]string, error) {
	return r.taskConfigsFor(ctx, algorithmID, true)
}

func (r *BrokerSubscriptionResolver) taskConfigsFor(
	ctx context.Context,
	algorithmID string,
	regions bool,
) (map[uint64]string, error) {
	if r.store == nil || r.streamHub == nil {
		return nil, nil
	}
	tasks, err := r.store.ListTasksByAlgorithm(ctx, algorithmID)
	if err != nil {
		return nil, fmt.Errorf("list tasks for algorithm %q: %w", algorithmID, err)
	}

	configs := make(map[uint64]string, len(tasks))
	owner := make(map[uint64]string, len(tasks))
	for _, tsk := range tasks {
		if !tsk.Enabled {
			continue
		}
		for _, algo := range tsk.Algorithms {
			if algo.AlgorithmID != algorithmID || !algo.Enabled {
				continue
			}
			sched, err := schedule.Parse(algo.ScheduleJSON)
			if err == nil && sched != nil && !sched.IsActiveAt(time.Now()) {
				continue
			}

			streamID, err := r.streamHub.ResolveAIStreamID(ctx, tsk.CameraID)
			if err != nil {
				return nil, fmt.Errorf("resolve stream id for camera %q: %w", tsk.CameraID, err)
			}

			cfg := algo.ConfigJSON
			if regions {
				cfg = algo.RegionConfigJSON
			}
			if cfg == "" {
				cfg = "{}"
			}
			if prev, ok := configs[streamID]; ok {
				if prev != cfg {
					r.log().Warn(
						"duplicate task config for the same stream and algorithm; keeping the first",
						zap.String("algorithm_id", algorithmID),
						zap.Uint64("stream_id", streamID),
						zap.String("kept_task_id", owner[streamID]),
						zap.String("dropped_task_id", tsk.ID),
					)
				}
				continue
			}
			configs[streamID] = cfg
			owner[streamID] = tsk.ID
		}
	}
	return configs, nil
}

// SyncBrokerSubscriptions resolves all FrameBroker socket paths for algorithmID,
// commits attach/release subscription changes atomically (releasing newly acquired
// unsubscribed streams on error), and applies max(sample_fps) across all enabled tasks.
func (r *BrokerSubscriptionResolver) SyncBrokerSubscriptions(
	ctx context.Context,
	algorithmID string,
) ([]string, error) {
	if r.store == nil || r.streamHub == nil {
		return nil, nil
	}
	tasks, err := r.store.ListTasksByAlgorithm(ctx, algorithmID)
	if err != nil {
		return nil, fmt.Errorf("list tasks for algorithm %q: %w", algorithmID, err)
	}

	wanted := make(map[string]struct{}, len(tasks))
	order := make([]string, 0, len(tasks))
	for _, tsk := range tasks {
		if !tsk.Enabled {
			continue
		}
		for _, algo := range tsk.Algorithms {
			if algo.AlgorithmID == algorithmID && algo.Enabled {
				sched, err := schedule.Parse(algo.ScheduleJSON)
				if err == nil && sched != nil && !sched.IsActiveAt(time.Now()) {
					continue
				}
				if _, err := ValidateSampleFPS(algo.SampleFPS); err != nil {
					return nil, fmt.Errorf("task %q algo %q: %w", tsk.ID, algo.AlgorithmID, err)
				}
				if _, ok := wanted[tsk.CameraID]; !ok {
					wanted[tsk.CameraID] = struct{}{}
					order = append(order, tsk.CameraID)
				}
			}
		}
	}

	// Stage 1: resolve all paths concurrently so multiple offline camera grace windows
	// do not stack serially. Roll back any newly acquired unsubscribed stream on failure.
	paths := make([]string, len(order))
	var resolvedMu sync.Mutex
	resolved := make([]string, 0, len(order))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, cameraID := range order {
		group.Go(func() error {
			path, err := r.streamHub.ResolveAIStreamBrokerPath(groupCtx, cameraID)
			if err != nil {
				return fmt.Errorf("resolve broker path for camera %q: %w", cameraID, err)
			}
			paths[i] = path
			resolvedMu.Lock()
			resolved = append(resolved, cameraID)
			resolvedMu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		for _, cameraID := range resolved {
			r.streamHub.ReleaseUnsubscribedAIStream(cameraID)
		}
		return nil, err
	}

	// Stage 2: commit subscription set.
	existing := r.streamHub.AICameraIDs()
	for _, cameraID := range order {
		r.streamHub.AttachAIStreamSubscriber(cameraID, algorithmID)
	}
	for _, cameraID := range existing {
		if _, ok := wanted[cameraID]; !ok {
			r.streamHub.ReleaseAIStreamSubscriber(cameraID, algorithmID)
		}
	}

	// Stage 3: push cross-package max(sample_fps) per camera.
	rateByCamera, err := r.publishRateByCamera(ctx)
	if err != nil {
		return nil, err
	}
	for cameraID, fps := range rateByCamera {
		if err := r.streamHub.SetAIPublishRate(ctx, cameraID, fps); err != nil {
			return nil, fmt.Errorf("set AI publish rate for camera %q: %w", cameraID, err)
		}
	}

	return paths, nil
}

func (r *BrokerSubscriptionResolver) publishRateByCamera(
	ctx context.Context,
) (map[string]uint32, error) {
	tasks, err := r.store.ListTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list analysis tasks for publish rate: %w", err)
	}
	rates := make(map[string]uint32)
	for _, tsk := range tasks {
		if !tsk.Enabled {
			continue
		}
		for _, algo := range tsk.Algorithms {
			if !algo.Enabled {
				continue
			}
			fps, err := ValidateSampleFPS(algo.SampleFPS)
			if err != nil {
				return nil, fmt.Errorf("task %q algo %q: %w", tsk.ID, algo.AlgorithmID, err)
			}
			if fps > rates[tsk.CameraID] {
				rates[tsk.CameraID] = fps
			}
		}
	}
	return rates, nil
}

// CropRefreshTimeout bounds the wait for refreshing an AI stream view after task save.
const CropRefreshTimeout = 200 * time.Millisecond

// CropRefreshListener refreshes the camera's AI analysis view whenever a task is saved
// without restarting the algorithm runner process.
type CropRefreshListener struct {
	refresher CropRefresher
	logger    *zap.Logger
}

// NewCropRefreshListener returns a TaskSavedListener bound to refresher.
func NewCropRefreshListener(refresher CropRefresher, logger *zap.Logger) CropRefreshListener {
	return CropRefreshListener{refresher: refresher, logger: logger}
}

// OnTaskSaved triggers a bounded crop refresh without blocking or failing the save path.
func (l CropRefreshListener) OnTaskSaved(ctx context.Context, _, cameraID string) {
	if l.refresher == nil || cameraID == "" {
		return
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CropRefreshTimeout)
	defer cancel()
	l.refresher.RefreshTaskCrop(refreshCtx, cameraID)
	if l.logger != nil {
		l.logger.Debug("refresh AI view after task save", zap.String("camera_id", cameraID))
	}
}
