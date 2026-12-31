package record

import "github.com/nikonikowuw/Zhulong/internal/contracts/eventtypes"

// Event contracts live in internal/contracts/eventtypes so downstream consumers such as
// internal/modules/alertpush do not import internal/modules/record solely for DTOs.
type EventType = eventtypes.EventType

const (
	EventTypeAlarm            = eventtypes.EventTypeAlarm
	EventTypeFaceRecognition  = eventtypes.EventTypeFaceRecognition
	EventTypePlateRecognition = eventtypes.EventTypePlateRecognition
)

type (
	FaceEventData    = eventtypes.FaceEventData
	VehicleEventData = eventtypes.VehicleEventData
	AlarmEventData   = eventtypes.AlarmEventData
	AlarmEvent       = eventtypes.AlarmEvent
	AlarmListener    = eventtypes.AlarmListener
)

// SnapshotJobOutput reports write completion for one snapshot output path.
type SnapshotJobOutput struct {
	RelPath string
	Written bool
}

// SnapshotJobResult summarizes the result of a snapshot write job.
type SnapshotJobResult struct {
	Outputs []SnapshotJobOutput
}

// SnapshotJobObserver observes snapshot job completion per target record.
type SnapshotJobObserver interface {
	OnSnapshotJobDone(targetTable, targetID string, result SnapshotJobResult)
}
