package camera

import "errors"

// Attach errors are package-local so callers use errors.Is without importing a
// second sentinel owner. Attach* is assembly-time only: it is not safe to call
// concurrently with runtime traffic, and it must not be used to swap a
// dependency after the hub has started.
var (
	ErrNilDependency   = errors.New("camera: nil dependency")
	ErrAlreadyAttached = errors.New("camera: dependency already attached")
)

// AttachAIConsumer registers the consumer of parsed AI inference results.
func (h *StreamHub) AttachAIConsumer(consumer AIResultConsumer) error {
	if consumer == nil {
		return ErrNilDependency
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.aiConsumer != nil {
		return ErrAlreadyAttached
	}
	h.aiConsumer = consumer
	return nil
}

// AttachRegionConfigProvider registers the compiled region configuration source.
func (h *StreamHub) AttachRegionConfigProvider(provider RegionConfigProvider) error {
	if provider == nil {
		return ErrNilDependency
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.regionProvider != nil {
		return ErrAlreadyAttached
	}
	h.regionProvider = provider
	return nil
}

// AttachTaskCropProvider registers the task-level crop window source.
func (h *StreamHub) AttachTaskCropProvider(provider TaskCropProvider) error {
	if provider == nil {
		return ErrNilDependency
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.taskCropProvider != nil {
		return ErrAlreadyAttached
	}
	h.taskCropProvider = provider
	return nil
}

// AttachClipPolicyProvider registers the per-camera recorder buffering policy source.
func (h *StreamHub) AttachClipPolicyProvider(provider ClipPolicyProvider) error {
	if provider == nil {
		return ErrNilDependency
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clipProvider != nil {
		return ErrAlreadyAttached
	}
	h.clipProvider = provider
	return nil
}
