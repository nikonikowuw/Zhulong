package camera

import (
	"errors"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type stubClipPolicyProvider struct {
	preMs   int64
	enabled bool
}

func (p *stubClipPolicyProvider) RecorderFor(string) (int64, bool) {
	return p.preMs, p.enabled
}

func TestStreamHubAttachRejectsNilAndDuplicate(t *testing.T) {
	cases := []struct {
		name      string
		attachNil func(*StreamHub) error
		attach    func(*StreamHub) error
	}{
		{
			name:      "AIConsumer",
			attachNil: func(h *StreamHub) error { return h.AttachAIConsumer(nil) },
			attach:    func(h *StreamHub) error { return h.AttachAIConsumer(&recordingAIResultConsumer{}) },
		},
		{
			name:      "RegionConfigProvider",
			attachNil: func(h *StreamHub) error { return h.AttachRegionConfigProvider(nil) },
			attach:    func(h *StreamHub) error { return h.AttachRegionConfigProvider(&mockRegionConfigProvider{}) },
		},
		{
			name:      "TaskCropProvider",
			attachNil: func(h *StreamHub) error { return h.AttachTaskCropProvider(nil) },
			attach:    func(h *StreamHub) error { return h.AttachTaskCropProvider(&stubCropProvider{}) },
		},
		{
			name:      "ClipPolicyProvider",
			attachNil: func(h *StreamHub) error { return h.AttachClipPolicyProvider(nil) },
			attach:    func(h *StreamHub) error { return h.AttachClipPolicyProvider(&stubClipPolicyProvider{}) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := NewStreamHub(nil, nil, nil, nil, nil, zap.NewNop())

			if err := tc.attachNil(hub); !errors.Is(err, ErrNilDependency) {
				t.Fatalf("attach(nil) error = %v, want ErrNilDependency", err)
			}
			if err := tc.attach(hub); err != nil {
				t.Fatalf("first attach error = %v, want nil", err)
			}
			if err := tc.attach(hub); !errors.Is(err, ErrAlreadyAttached) {
				t.Fatalf("second attach error = %v, want ErrAlreadyAttached", err)
			}
		})
	}
}

func TestSchedulerAndHandlerAttachRejectNilAndDuplicate(t *testing.T) {
	scheduler := NewHealthScheduler(nil, nil, nil, nil, nil, zap.NewNop())
	if err := scheduler.AttachPacketActivitySource(nil); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("AttachPacketActivitySource(nil) error = %v, want ErrNilDependency", err)
	}
	if err := scheduler.AttachPacketActivitySource(packetActivityStub{}); err != nil {
		t.Fatalf("first AttachPacketActivitySource error = %v, want nil", err)
	}
	if err := scheduler.AttachPacketActivitySource(packetActivityStub{}); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second AttachPacketActivitySource error = %v, want ErrAlreadyAttached", err)
	}

	handler := NewHandler(nil, nil, nil, zap.NewNop())
	extractor := func(*gin.Context) string { return "" }
	if err := handler.AttachSessionTokenExtractor(nil); !errors.Is(err, ErrNilDependency) {
		t.Fatalf("AttachSessionTokenExtractor(nil) error = %v, want ErrNilDependency", err)
	}
	if err := handler.AttachSessionTokenExtractor(extractor); err != nil {
		t.Fatalf("first AttachSessionTokenExtractor error = %v, want nil", err)
	}
	if err := handler.AttachSessionTokenExtractor(extractor); !errors.Is(err, ErrAlreadyAttached) {
		t.Fatalf("second AttachSessionTokenExtractor error = %v, want ErrAlreadyAttached", err)
	}
}
