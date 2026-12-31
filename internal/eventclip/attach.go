package eventclip

import (
	"context"
	"errors"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// EventClipAttacher updates clip_id and clip_offset_ms on an event row owned by
// the record domain so recording never writes alarms/recognitions directly.
type EventClipAttacher interface {
	AttachClip(ctx context.Context, kind EventKind, eventID, clipID string, offsetMs int64) error
}

// Attach errors are package-local. Attach* is assembly-time only and may be
// called once per dependency; it is not safe to call concurrently with a
// running service.
var (
	ErrNilDependency   = errors.New("recording: nil dependency")
	ErrAlreadyAttached = errors.New("recording: dependency already attached")
)

// AttachEventClipAttacher installs the cross-domain event clip attachment hook.
func (s *Service) AttachEventClipAttacher(a EventClipAttacher) error {
	if a == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.eventAttacher != nil {
		return ErrAlreadyAttached
	}
	s.eventAttacher = a
	return nil
}

// AttachRetentionDaysProvider installs the failed-row retention source.
func (s *Service) AttachRetentionDaysProvider(p RetentionDaysProvider) error {
	if p == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.retention != nil {
		return ErrAlreadyAttached
	}
	s.retention = p
	return nil
}

// AttachFileChecker installs the media-file existence checker.
func (s *Service) AttachFileChecker(c ClipFileChecker) error {
	if c == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.fileChecker != nil {
		return ErrAlreadyAttached
	}
	s.fileChecker = c
	return nil
}

// AttachFileStore installs the unified filestore backend for remote uploads.
func (s *Service) AttachFileStore(store filestore.Store) error {
	if store == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.fileStore != nil {
		return ErrAlreadyAttached
	}
	s.fileStore = store
	return nil
}

// AttachTargetProvider installs the local-vs-spool target resolver.
func (s *Service) AttachTargetProvider(p StorageTargetProvider) error {
	if p == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.targetProvider != nil {
		return ErrAlreadyAttached
	}
	s.targetProvider = p
	return nil
}
