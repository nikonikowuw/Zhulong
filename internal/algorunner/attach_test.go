package algorunner

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
)

type attachBrokerResolver struct{}

func (attachBrokerResolver) SyncBrokerSubscriptions(context.Context, string) ([]string, error) {
	return nil, nil
}

func newAttachTestSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	s := NewSupervisor(nil, Runtime{}, DefaultRecoveryOptions(), zap.NewNop())
	t.Cleanup(func() { s.StopAll(10 * time.Millisecond) })
	return s
}

func TestSupervisorAttachBrokerSubscriptionResolverRejectsNilAndDuplicate(t *testing.T) {
	s := newAttachTestSupervisor(t)

	if err := s.AttachBrokerSubscriptionResolver(nil); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("attach(nil) error = %v, want ErrNilDependency", err)
	}
	if err := s.AttachBrokerSubscriptionResolver(attachBrokerResolver{}); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := s.AttachBrokerSubscriptionResolver(attachBrokerResolver{}); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
	}
}

func TestSupervisorAttachGallerySyncRejectsNilAndDuplicate(t *testing.T) {
	s := newAttachTestSupervisor(t)
	provider := &gallerySyncFakeProvider{}
	broadcaster := NewGalleryBroadcaster(nil, zap.NewNop())

	if err := s.AttachGallerySync(nil, broadcaster); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("attach(nil provider) error = %v, want ErrNilDependency", err)
	}
	if err := s.AttachGallerySync(provider, nil); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("attach(nil broadcaster) error = %v, want ErrNilDependency", err)
	}
	if err := s.AttachGallerySync(provider, broadcaster); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := s.AttachGallerySync(provider, broadcaster); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
	}
	if s.galleryReconcileStarted {
		t.Fatal("AttachGallerySync must not launch reconcile loop before StartGalleryReconcile")
	}
	s.StartGalleryReconcile()
	if !s.galleryReconcileStarted {
		t.Fatal("expected StartGalleryReconcile to start reconcile loop")
	}
}

func TestSupervisorStartAlgorithmAfterStopAllReturnsStopped(t *testing.T) {
	s := newAttachTestSupervisor(t)
	s.StopAll(10 * time.Millisecond)

	err := s.StartAlgorithm(context.Background(), PackageMeta{ID: "algo-1", Version: "1.0.0"})
	if !errors.Is(err, ErrSupervisorStopped) {
		t.Fatalf("StartAlgorithm after StopAll error = %v, want ErrSupervisorStopped", err)
	}
}

func TestSupervisorAttachTaskConfigRejectsNilAndDuplicate(t *testing.T) {
	s := newAttachTestSupervisor(t)
	provider := &staticTaskConfigProvider{}
	broadcaster := NewTaskConfigBroadcaster(nil, zap.NewNop())

	if err := s.AttachTaskConfig(nil, broadcaster); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("attach(nil provider) error = %v, want ErrNilDependency", err)
	}
	if err := s.AttachTaskConfig(provider, nil); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("attach(nil broadcaster) error = %v, want ErrNilDependency", err)
	}
	if err := s.AttachTaskConfig(provider, broadcaster); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := s.AttachTaskConfig(provider, broadcaster); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
	}
}
