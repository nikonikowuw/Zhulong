package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"go.uber.org/zap"
)

// attachRemoteForTest wires only the fields a focused test needs, bypassing the
// production AttachRemoteDependencies validation (which requires the full set).
func attachRemoteForTest(s *Service, d RemoteDependencies) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Store != nil {
		s.remoteStore = d.Store
	}
	if d.PruneProvider != nil {
		s.remoteProvider = d.PruneProvider
	}
	if d.ClipReconciler != nil {
		s.onRemoteClipsDeleted = d.ClipReconciler
	}
	if d.MigrationSource != nil {
		s.migrationSource = d.MigrationSource
	}
	if d.AsyncJobs != nil {
		s.asyncJobs = d.AsyncJobs
	}
	if d.ConfigChanged != nil {
		s.onConfigChanged = d.ConfigChanged
	}
}

func attachRetentionForTest(s *Service, h RetentionHooks) {
	s.mu.Lock()
	if h.AfterPrune != nil {
		s.afterPrune = h.AfterPrune
	}
	if h.AfterEmergencyAlarmPrune != nil {
		s.afterEmergencyAlarmPrune = h.AfterEmergencyAlarmPrune
	}
	s.mu.Unlock()
	if h.EvidenceGuard != nil {
		s.cleaner.SetEvidenceGuard(h.EvidenceGuard)
	}
	if h.EmergencyAlarmHelper != nil {
		s.cleaner.SetEmergencyAlarmHelper(h.EmergencyAlarmHelper)
	}
}

func fullRemoteDependencies() RemoteDependencies {
	return RemoteDependencies{
		Store:           filestore.NewMemoryDriver(),
		PruneProvider:   &stubRemotePruneProvider{},
		ClipReconciler:  func(context.Context, []string) error { return nil },
		MigrationSource: &stubMigrationSource{},
	}
}

func TestAttachRemoteDependenciesRejectsMissingRequiredFields(t *testing.T) {
	cases := []struct {
		name string
		drop func(*RemoteDependencies)
	}{
		{name: "Store", drop: func(d *RemoteDependencies) { d.Store = nil }},
		{name: "PruneProvider", drop: func(d *RemoteDependencies) { d.PruneProvider = nil }},
		{name: "ClipReconciler", drop: func(d *RemoteDependencies) { d.ClipReconciler = nil }},
		{name: "MigrationSource", drop: func(d *RemoteDependencies) { d.MigrationSource = nil }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(ServiceDeps{Logger: zap.NewNop()})
			deps := fullRemoteDependencies()
			tc.drop(&deps)

			if err := svc.AttachRemoteDependencies(deps); !errors.Is(err, ErrNilDependency) {
				t.Fatalf("AttachRemoteDependencies() error = %v, want ErrNilDependency", err)
			}
		})
	}
}

func TestAttachRemoteDependenciesRejectsDuplicate(t *testing.T) {
	svc := NewService(ServiceDeps{Logger: zap.NewNop()})
	deps := fullRemoteDependencies()

	if err := svc.AttachRemoteDependencies(deps); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := svc.AttachRemoteDependencies(deps); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
	}
}

func TestAttachRemoteDependenciesInstallsOptionalFields(t *testing.T) {
	svc := NewService(ServiceDeps{Logger: zap.NewNop()})
	deps := fullRemoteDependencies()
	configChanged := func(context.Context, *StorageConfig) {}
	deps.ConfigChanged = configChanged

	if err := svc.AttachRemoteDependencies(deps); err != nil {
		t.Fatalf("attach error = %v, want nil", err)
	}
	if svc.onConfigChanged == nil {
		t.Fatal("ConfigChanged was not installed")
	}
}

func fullRetentionHooks() RetentionHooks {
	return RetentionHooks{
		AfterPrune:               func(context.Context, []string) {},
		AfterEmergencyAlarmPrune: func(context.Context, []string, []string) {},
	}
}

func TestAttachRetentionHooksRejectsMissingRequiredCallbacks(t *testing.T) {
	cases := []struct {
		name string
		drop func(*RetentionHooks)
	}{
		{name: "AfterPrune", drop: func(h *RetentionHooks) { h.AfterPrune = nil }},
		{name: "AfterEmergencyAlarmPrune", drop: func(h *RetentionHooks) { h.AfterEmergencyAlarmPrune = nil }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(ServiceDeps{Logger: zap.NewNop()})
			hooks := fullRetentionHooks()
			tc.drop(&hooks)

			if err := svc.AttachRetentionHooks(hooks); !errors.Is(err, ErrNilDependency) {
				t.Fatalf("AttachRetentionHooks() error = %v, want ErrNilDependency", err)
			}
		})
	}
}

func TestAttachRetentionHooksRejectsDuplicate(t *testing.T) {
	svc := NewService(ServiceDeps{Logger: zap.NewNop()})
	hooks := fullRetentionHooks()

	if err := svc.AttachRetentionHooks(hooks); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := svc.AttachRetentionHooks(hooks); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
	}
}

func TestHandlerAttachActorExtractorRejectsNilAndDuplicate(t *testing.T) {
	handler := NewHandler(nil, zap.NewNop())
	extractor := func(context.Context) (string, bool) { return "", false }

	if err := handler.AttachActorExtractor(nil); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("AttachActorExtractor(nil) error = %v, want ErrNilDependency", err)
	}
	if err := handler.AttachActorExtractor(extractor); err != nil {
		t.Fatalf("first AttachActorExtractor error = %v, want nil", err)
	}
	if err := handler.AttachActorExtractor(extractor); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second AttachActorExtractor error = %v, want ErrAlreadyAttached", err)
	}
}
