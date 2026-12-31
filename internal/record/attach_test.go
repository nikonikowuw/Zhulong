package record_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/record"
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
