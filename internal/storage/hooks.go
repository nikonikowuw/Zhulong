package storage

import (
	"context"
	"errors"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// Attach errors are package-local so callers use errors.Is without importing a
// second sentinel owner. Attach* is assembly-time only; it is not safe to call
// concurrently with cleanup or migration traffic.
var (
	ErrNilDependency   = errors.New("storage: nil dependency")
	ErrAlreadyAttached = errors.New("storage: dependency already attached")
)

// RemoteDependencies groups the collaborators used by SQLite-indexed remote
// cleanup and local-to-remote migration. Store, PruneProvider, ClipReconciler
// and MigrationSource are required; AsyncJobs and ConfigChanged are optional
// (tests and embedding hosts may omit them).
type RemoteDependencies struct {
	Store           filestore.Store
	PruneProvider   RemotePruneProvider
	ClipReconciler  RemoteClipReconciler
	MigrationSource MigrationSource
	AsyncJobs       AsyncJobService
	ConfigChanged   func(context.Context, *StorageConfig)
}

// AttachRemoteDependencies installs the remote-cleanup and migration graph.
func (s *Service) AttachRemoteDependencies(d RemoteDependencies) error {
	if d.Store == nil || d.PruneProvider == nil || d.ClipReconciler == nil || d.MigrationSource == nil {
		return ErrNilDependency
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteStore != nil {
		return ErrAlreadyAttached
	}
	s.remoteStore = d.Store
	s.remoteProvider = d.PruneProvider
	s.onRemoteClipsDeleted = d.ClipReconciler
	s.migrationSource = d.MigrationSource
	s.asyncJobs = d.AsyncJobs
	s.onConfigChanged = d.ConfigChanged
	return nil
}

// RetentionHooks groups the record-domain reconciliation callbacks.
//
// AfterPrune and AfterEmergencyAlarmPrune are required: they delete the rows
// whose files storage just removed. EvidenceGuard and EmergencyAlarmHelper are
// optional and leave storage fail-open / helper-less when nil.
type RetentionHooks struct {
	AfterPrune               func(context.Context, []string)
	AfterEmergencyAlarmPrune func(context.Context, []string, []string)
	EvidenceGuard            EvidenceGuard
	EmergencyAlarmHelper     EmergencyAlarmHelper
}

// AttachRetentionHooks installs the record-domain reconciliation callbacks.
func (s *Service) AttachRetentionHooks(h RetentionHooks) error {
	if h.AfterPrune == nil || h.AfterEmergencyAlarmPrune == nil {
		return ErrNilDependency
	}
	s.mu.Lock()
	if s.afterPrune != nil || s.afterEmergencyAlarmPrune != nil {
		s.mu.Unlock()
		return ErrAlreadyAttached
	}
	s.afterPrune = h.AfterPrune
	s.afterEmergencyAlarmPrune = h.AfterEmergencyAlarmPrune
	s.mu.Unlock()

	s.cleaner.SetEvidenceGuard(h.EvidenceGuard)
	s.cleaner.SetEmergencyAlarmHelper(h.EmergencyAlarmHelper)
	return nil
}
