package eventclip

import (
	"context"
	"errors"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"go.uber.org/zap"
)

type stubClipFileChecker struct{}

func (stubClipFileChecker) ClipFileExists(context.Context, string) (bool, error) { return false, nil }

type stubStorageTargetProvider struct{}

func (stubStorageTargetProvider) RecordingTarget(context.Context) (StorageTarget, error) {
	return StorageTarget{}, nil
}

func TestServiceAttachRejectsNilAndDuplicate(t *testing.T) {
	days := RetentionDaysFunc(func(context.Context) (int, error) { return 7, nil })
	store := filestore.NewMemoryDriver()

	cases := []struct {
		name      string
		attachNil func(*Service) error
		attach    func(*Service) error
	}{
		{
			name:      "RetentionDaysProvider",
			attachNil: func(s *Service) error { return s.AttachRetentionDaysProvider(nil) },
			attach:    func(s *Service) error { return s.AttachRetentionDaysProvider(days) },
		},
		{
			name:      "FileChecker",
			attachNil: func(s *Service) error { return s.AttachFileChecker(nil) },
			attach:    func(s *Service) error { return s.AttachFileChecker(stubClipFileChecker{}) },
		},
		{
			name:      "FileStore",
			attachNil: func(s *Service) error { return s.AttachFileStore(nil) },
			attach:    func(s *Service) error { return s.AttachFileStore(store) },
		},
		{
			name:      "TargetProvider",
			attachNil: func(s *Service) error { return s.AttachTargetProvider(nil) },
			attach:    func(s *Service) error { return s.AttachTargetProvider(stubStorageTargetProvider{}) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(nil, nil, nil, nil, zap.NewNop(), Options{})

			if err := tc.attachNil(svc); !errors.Is(err, ErrNilDependency) {
				t.Fatalf("attach(nil) error = %v, want ErrNilDependency", err)
			}
			if err := tc.attach(svc); err != nil {
				t.Fatalf("first attach error = %v, want nil", err)
			}
			if err := tc.attach(svc); !errors.Is(err, ErrAlreadyAttached) {
				t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
			}
		})
	}
}
