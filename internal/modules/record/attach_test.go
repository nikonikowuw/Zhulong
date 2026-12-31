package record_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"go.uber.org/zap"
)

type attachAlarmListener struct{}

func (attachAlarmListener) OnAlarm(context.Context, record.AlarmEvent) {}

func TestServiceAttachAlarmListenerRejectsNilAndDuplicate(t *testing.T) {
	svc := record.NewService(nil, zap.NewNop())

	if err := svc.AttachAlarmListener(nil); !errors.Is(err, record.ErrNilDependency) {
		t.Fatalf("attach(nil) error = %v, want record.ErrNilDependency", err)
	}
	if err := svc.AttachAlarmListener(attachAlarmListener{}); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := svc.AttachAlarmListener(attachAlarmListener{}); !errors.Is(err, record.ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want record.ErrAlreadyAttached", err)
	}
}

type attachPathCleaner struct{}

func (attachPathCleaner) ClearRecordSnapshotPaths(context.Context, string, string) error {
	return nil
}

func TestServiceAndSnapshotAttachRejectNilAndDuplicate(t *testing.T) {
	svc := record.NewService(nil, zap.NewNop())
	snapshots := record.NewSnapshotStore(nil, nil, nil, 0, zap.NewNop())

	if err := svc.AttachSnapshotStore(nil); !errors.Is(err, record.ErrNilDependency) {
		t.Fatalf("AttachSnapshotStore(nil) error = %v, want record.ErrNilDependency", err)
	}
	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("first AttachSnapshotStore error = %v, want nil", err)
	}
	if err := svc.AttachSnapshotStore(snapshots); !errors.Is(err, record.ErrAlreadyAttached) {
		t.Fatalf("second AttachSnapshotStore error = %v, want record.ErrAlreadyAttached", err)
	}

	memStore := filestore.NewMemoryDriver()
	if err := snapshots.AttachFileStore(nil); !errors.Is(err, record.ErrNilDependency) {
		t.Fatalf("AttachFileStore(nil) error = %v, want record.ErrNilDependency", err)
	}
	if err := snapshots.AttachFileStore(memStore); err != nil {
		t.Fatalf("first AttachFileStore error = %v, want nil", err)
	}
	if err := snapshots.AttachFileStore(memStore); !errors.Is(err, record.ErrAlreadyAttached) {
		t.Fatalf("second AttachFileStore error = %v, want record.ErrAlreadyAttached", err)
	}

	if err := snapshots.AttachPathCleaner(nil); !errors.Is(err, record.ErrNilDependency) {
		t.Fatalf("AttachPathCleaner(nil) error = %v, want record.ErrNilDependency", err)
	}
	if err := snapshots.AttachPathCleaner(attachPathCleaner{}); err != nil {
		t.Fatalf("first AttachPathCleaner error = %v, want nil", err)
	}
	if err := snapshots.AttachPathCleaner(attachPathCleaner{}); !errors.Is(err, record.ErrAlreadyAttached) {
		t.Fatalf("second AttachPathCleaner error = %v, want record.ErrAlreadyAttached", err)
	}
}
