package task_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/modules/task"
	"go.uber.org/zap"
)

type attachTaskSavedListener struct{}

func (attachTaskSavedListener) OnTaskSaved(context.Context, string, string) {}

func TestServiceAttachTaskSavedListenerRejectsNilAndDuplicate(t *testing.T) {
	svc := task.NewService(nil, nil, nil, zap.NewNop())

	if err := svc.AttachTaskSavedListener(nil); !errors.Is(err, task.ErrNilDependency) {
		t.Fatalf("attach(nil) error = %v, want task.ErrNilDependency", err)
	}
	if err := svc.AttachTaskSavedListener(attachTaskSavedListener{}); err != nil {
		t.Fatalf("first attach error = %v, want nil", err)
	}
	if err := svc.AttachTaskSavedListener(attachTaskSavedListener{}); !errors.Is(err, task.ErrAlreadyAttached) {
		t.Fatalf("second attach error = %v, want task.ErrAlreadyAttached", err)
	}
}
