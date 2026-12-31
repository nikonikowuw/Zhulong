package record

// Paginated query APIs and candidate enrichment for recognitions, alarms, and captures.

import (
	"context"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
)

// =========================================================================
// Query APIs
// =========================================================================

// ListRecognitions returns filtered and paginated RecognitionResponse items.
func (s *Service) ListRecognitions(
	ctx context.Context,
	filter RecognitionFilter,
) ([]RecognitionResponse, int64, error) {
	items, total, err := s.store.ListRecognitions(ctx, filter)
	if err != nil {
		return nil, 0, apperr.Internal("INTERNAL_ERROR", "failed to list recognitions", err)
	}
	responses := make([]RecognitionResponse, len(items))
	for i := range items {
		responses[i] = items[i].ToResponse()
	}
	s.enrichRecognitionCandidates(ctx, responses)
	s.attachRecognitionClips(ctx, items, responses)
	return responses, total, nil
}

// GetRecognition returns a single RecognitionResponse by ID.
func (s *Service) GetRecognition(ctx context.Context, id string) (*RecognitionResponse, error) {
	item, err := s.store.GetRecognitionByID(ctx, id)
	if err != nil {
		return nil, apperr.Internal("INTERNAL_ERROR", "failed to get recognition", err)
	}
	if item == nil {
		return nil, apperr.NotFound("RECOGNITION_NOT_FOUND", "recognition not found", nil)
	}
	responses := []RecognitionResponse{item.ToResponse()}
	s.enrichRecognitionCandidates(ctx, responses)
	s.attachRecognitionClips(ctx, []Recognition{*item}, responses)
	return &responses[0], nil
}

// enrichRecognitionCandidates batch-resolves candidate face IDs against the local
// person gallery so each candidate carries its owning persons.id (PersonRowID) for
// fetching /persons/{personRowId}/faces/{faceId}/image.
func (s *Service) enrichRecognitionCandidates(ctx context.Context, responses []RecognitionResponse) {
	if len(responses) == 0 {
		return
	}
	var faceIDs []string
	for i := range responses {
		for j := range responses[i].Candidates {
			if fid := responses[i].Candidates[j].FaceID; fid != "" {
				faceIDs = append(faceIDs, fid)
			}
		}
	}
	if len(faceIDs) == 0 {
		return
	}
	gallery := s.resolveGalleryFaces(ctx, faceIDs)
	if len(gallery) == 0 {
		return
	}
	for i := range responses {
		for j := range responses[i].Candidates {
			cand := &responses[i].Candidates[j]
			ref, ok := gallery[cand.FaceID]
			if !ok {
				continue
			}
			cand.PersonRowID = ref.PersonRowID
			if cand.PersonName == "" && ref.PersonName != "" {
				cand.PersonName = ref.PersonName
			}
		}
	}
}

// ListAlarms returns filtered and paginated AlarmResponse items.
func (s *Service) ListAlarms(ctx context.Context, filter AlarmFilter) ([]AlarmResponse, int64, error) {
	items, total, err := s.store.ListAlarms(ctx, filter)
	if err != nil {
		return nil, 0, apperr.Internal("INTERNAL_ERROR", "failed to list alarms", err)
	}
	responses := make([]AlarmResponse, len(items))
	for i := range items {
		responses[i] = items[i].ToResponse()
	}
	s.attachAlarmClips(ctx, items, responses)
	return responses, total, nil
}

// GetAlarm returns a single AlarmResponse by ID.
func (s *Service) GetAlarm(ctx context.Context, id string) (*AlarmResponse, error) {
	item, err := s.store.GetAlarmByID(ctx, id)
	if err != nil {
		return nil, apperr.Internal("INTERNAL_ERROR", "failed to get alarm", err)
	}
	if item == nil {
		return nil, apperr.NotFound("ALARM_NOT_FOUND", "alarm not found", nil)
	}
	responses := []AlarmResponse{item.ToResponse()}
	s.attachAlarmClips(ctx, []Alarm{*item}, responses)
	return &responses[0], nil
}

// ListCaptures returns filtered and paginated CaptureResponse items.
func (s *Service) ListCaptures(ctx context.Context, filter CaptureFilter) ([]CaptureResponse, int64, error) {
	items, total, err := s.store.ListCaptures(ctx, filter)
	if err != nil {
		return nil, 0, apperr.Internal("INTERNAL_ERROR", "failed to list captures", err)
	}
	responses := make([]CaptureResponse, len(items))
	for i := range items {
		responses[i] = items[i].ToResponse()
	}
	return responses, total, nil
}

// GetCapture returns a single CaptureResponse by ID.
func (s *Service) GetCapture(ctx context.Context, id string) (*CaptureResponse, error) {
	item, err := s.store.GetCaptureByID(ctx, id)
	if err != nil {
		return nil, apperr.Internal("INTERNAL_ERROR", "failed to get capture", err)
	}
	if item == nil {
		return nil, apperr.NotFound("CAPTURE_NOT_FOUND", "capture not found", nil)
	}
	resp := item.ToResponse()
	return &resp, nil
}

// ListAlarmTypes returns all unique alarm types present in the record store.
func (s *Service) ListAlarmTypes(ctx context.Context) ([]string, error) {
	types, err := s.store.ListDistinctAlarmTypes(ctx)
	if err != nil {
		return nil, apperr.Internal("INTERNAL_ERROR", "failed to list alarm types", err)
	}
	return types, nil
}

// ListTargetTypes returns all unique capture target types present in the record store.
func (s *Service) ListTargetTypes(ctx context.Context) ([]string, error) {
	types, err := s.store.ListDistinctTargetTypes(ctx)
	if err != nil {
		return nil, apperr.Internal("INTERNAL_ERROR", "failed to list target types", err)
	}
	return types, nil
}
