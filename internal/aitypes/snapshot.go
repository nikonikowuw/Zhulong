package aitypes

// MaxSnapshotBoxes is the maximum number of crop boxes carried by one snapshot
// request, matching ZHULONG_SNAPSHOT_MAX_BOXES in the native C ABI.
const MaxSnapshotBoxes = 8

// DefaultSnapshotQuality is the default JPEG quality when 0 is supplied.
const DefaultSnapshotQuality = 85

// SnapshotBox is a normalized crop rectangle [x1, y1, x2, y2] in [0.0, 1.0].
type SnapshotBox [4]float64

// SnapshotSource identifies the frame actually captured by the native engine.
type SnapshotSource struct {
	PTS           int64
	CaptureTimeMs int64
	Exact         bool
}

// SnapshotImage is one JPEG image produced by a snapshot request.
// BoxIndex == -1 is the full frame; >= 0 corresponds to SnapshotOptions.Boxes[i].
type SnapshotImage struct {
	BoxIndex int
	Width    int
	Height   int
	JPEG     []byte
	Source   SnapshotSource
}

// SnapshotOptions controls JPEG encoding and frame matching for one snapshot.
type SnapshotOptions struct {
	Quality       int
	PTS           int64
	CaptureTimeMs int64
	Boxes         []SnapshotBox
}
