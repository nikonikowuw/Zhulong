package app

// Cross-domain adapters for task/algorithm specs, storage audit, and GB28181.

import (
	"context"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/modules/audit"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/gb28181"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/modules/task"
)

// algorithmSpecAdapter bridges algorithm.Spec to task.AlgorithmSpec so
// algorithm does not import task.
type algorithmSpecAdapter struct {
	svc *algorithm.Service
}

func (a algorithmSpecAdapter) GetAlgorithmSpec(ctx context.Context, idOrName string) (*task.AlgorithmSpec, error) {
	spec, err := a.svc.GetAlgorithmSpec(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	return &task.AlgorithmSpec{
		ID:               spec.ID,
		Name:             spec.Name,
		ConfigSchemaJSON: spec.ConfigSchemaJSON,
		ComputeCost:      spec.ComputeCost,
		Status:           spec.Status,
	}, nil
}

// storageAuditorAdapter bridges audit.Service to storage.SystemEventRecorder
// so storage does not import internal/modules/audit directly.
type storageAuditorAdapter struct {
	svc *audit.Service
}

func (a storageAuditorAdapter) Record(entry storage.AuditEntry) {
	if a.svc == nil {
		return
	}
	a.svc.Record(audit.Entry{
		Username: entry.Username,
		IP:       entry.IP,
		Action:   entry.Action,
		Target:   entry.Target,
		Detail:   entry.Detail,
		Status:   entry.Status,
	})
}

func (a storageAuditorAdapter) RecordSystem(action, target, detail string, err error) {
	if a.svc == nil {
		return
	}
	a.svc.RecordSystem(action, target, detail, err)
}

func auditActorExtractor(ctx context.Context) (string, bool) {
	actor, ok := audit.FromContext(ctx)
	return actor.Username, ok
}

// gb28181CameraCreatorAdapter bridges camera.CameraService to gb28181.CameraCreator
// so gb28181 does not import internal/modules/camera (CGO/FFmpeg).
type gb28181CameraCreatorAdapter struct {
	svc *camera.CameraService
}

func (a gb28181CameraCreatorAdapter) CreateGB28181Camera(
	ctx context.Context,
	params gb28181.CreateGB28181CameraParams,
) (*gb28181.CameraResponse, error) {
	resp, err := a.svc.CreateGB28181Camera(ctx, camera.CreateGB28181CameraParams{
		DeviceID:         params.DeviceID,
		ChannelID:        params.ChannelID,
		Name:             params.Name,
		ResolutionWidth:  params.ResolutionWidth,
		ResolutionHeight: params.ResolutionHeight,
	})
	if err != nil {
		return nil, err
	}
	streams := make([]gb28181.StreamResponse, len(resp.Streams))
	for i, s := range resp.Streams {
		var rs *gb28181.StreamStateInfo
		if s.RuntimeState != nil {
			rs = &gb28181.StreamStateInfo{
				LastCheckedAt:       s.RuntimeState.LastCheckedAt,
				LastSuccessAt:       s.RuntimeState.LastSuccessAt,
				Role:                s.RuntimeState.Role,
				Health:              s.RuntimeState.Health,
				Session:             s.RuntimeState.Session,
				EvidenceType:        s.RuntimeState.EvidenceType,
				Reason:              s.RuntimeState.Reason,
				ErrorMessage:        s.RuntimeState.ErrorMessage,
				ConsecutiveFailures: s.RuntimeState.ConsecutiveFailures,
			}
		}
		streams[i] = gb28181.StreamResponse{
			UpdatedAt:    s.UpdatedAt,
			CreatedAt:    s.CreatedAt,
			FPS:          s.FPS,
			RuntimeState: rs,
			RTSPURL:      s.RTSPURL,
			Transport:    s.Transport,
			Codec:        s.Codec,
			Host:         s.Host,
			FPSString:    s.FPSString,
			Protocol:     s.Protocol,
			Role:         s.Role,
			Width:        s.Width,
			Height:       s.Height,
			ID:           s.ID,
		}
	}
	return &gb28181.CameraResponse{
		UpdatedAt:     resp.UpdatedAt,
		CreatedAt:     resp.CreatedAt,
		LastSuccessAt: resp.LastSuccessAt,
		LastCheckedAt: resp.LastCheckedAt,
		Name:          resp.Name,
		ID:            resp.ID,
		Health:        resp.Health,
		Session:       resp.Session,
		Reason:        resp.Reason,
		Streams:       streams,
		Revision:      resp.Revision,
		Stale:         resp.Stale,
		Degraded:      resp.Degraded,
		Enabled:       resp.Enabled,
	}, nil
}
