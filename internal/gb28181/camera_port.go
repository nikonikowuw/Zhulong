package gb28181

import "time"

// IsGB28181ID reports whether id is a valid 20-digit GB/T 28181 device or channel code.
func IsGB28181ID(id string) bool {
	if len(id) != 20 {
		return false
	}
	for i := range len(id) {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

// CreateGB28181CameraParams carries the channel fields needed to provision a camera.
type CreateGB28181CameraParams struct {
	DeviceID         string
	ChannelID        string
	Name             string
	ResolutionWidth  int
	ResolutionHeight int
}

// StreamStateInfo mirrors the camera stream runtime state projection for Swagger/JSON parity.
type StreamStateInfo struct {
	LastCheckedAt       *time.Time `json:"lastCheckedAt,omitempty"`
	LastSuccessAt       *time.Time `json:"lastSuccessAt,omitempty"`
	Role                string     `json:"role"`
	Health              string     `json:"health"`
	Session             string     `json:"session"`
	EvidenceType        string     `json:"evidenceType"`
	Reason              string     `json:"reason,omitempty"`
	ErrorMessage        string     `json:"errorMessage,omitempty"`
	ConsecutiveFailures int        `json:"consecutiveFailures"`
}

// StreamResponse mirrors camera stream info in the add-channel-as-camera response.
type StreamResponse struct {
	UpdatedAt    time.Time        `json:"updatedAt"`
	CreatedAt    time.Time        `json:"createdAt"`
	FPS          *float64         `json:"fps"`
	RuntimeState *StreamStateInfo `json:"runtimeState,omitempty"`
	RTSPURL      string           `json:"rtspUrl"`
	Transport    string           `json:"transport"`
	Codec        string           `json:"codec"`
	Host         string           `json:"host"`
	FPSString    string           `json:"fpsString"`
	Protocol     string           `json:"protocol"`
	Role         string           `json:"role"`
	Width        int              `json:"width"`
	Height       int              `json:"height"`
	ID           int64            `json:"id"`
}

// CameraResponse mirrors camera.CameraResponse so gb28181 does not import camera
// (which transitively pulls CGO and static FFmpeg).
type CameraResponse struct {
	UpdatedAt     time.Time        `json:"updatedAt"`
	CreatedAt     time.Time        `json:"createdAt"`
	LastSuccessAt *time.Time       `json:"lastSuccessAt,omitempty"`
	LastCheckedAt *time.Time       `json:"lastCheckedAt,omitempty"`
	Name          string           `json:"name"`
	ID            string           `json:"id"`
	Health        string           `json:"health"`
	Session       string           `json:"session"`
	Reason        string           `json:"reason,omitempty"`
	Streams       []StreamResponse `json:"streams"`
	Revision      int64            `json:"revision"`
	Stale         bool             `json:"stale"`
	Degraded      bool             `json:"degraded"`
	Enabled       bool             `json:"enabled"`
}
