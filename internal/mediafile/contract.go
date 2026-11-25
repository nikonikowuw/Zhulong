package mediafile

import (
	"context"
)

// MediaRootProvider resolves the currently active media root directory.
//
// The media root has a single source of truth: the storage configuration. This
// service must never keep its own copy of the path, otherwise a hot switch in
// storage would leave media reads pinned to the previous disk.
type MediaRootProvider interface {
	MediaRoot(ctx context.Context) (string, error)
}

// DeliveryModeProvider reports the active HTTP delivery mode ("proxy" or "redirect").
type DeliveryModeProvider interface {
	DeliveryMode(ctx context.Context) string
}
