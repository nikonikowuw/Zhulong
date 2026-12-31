//go:build linux

package mediafile

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// TestHandlerLocalRootFallthroughIsServiceUnavailable drives the real
// LocalDriver through the fallthrough branch: synthetic mount telemetry reports
// a device id that differs from the host root device while the mount itself
// resolved back to that root device, which is exactly what happens when an
// external disk with the media root silently drops off.
//
// The expectation is 503, not 500: the root is temporarily unusable and that is
// expressed by apperr.KindUnavailable.
func TestHandlerLocalRootFallthroughIsServiceUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)

	fixture := newFixtureRoot(t)
	const syntheticDevice = uint64(999001)
	inspector := &stubMountInspector{
		telemetry: filestore.MountTelemetry{DeviceID: syntheticDevice},
		rootDev:   syntheticDevice,
	}

	handler := NewHandler(newFixtureService(t, fixture.path, inspector))
	router := gin.New()
	handler.RegisterRoutes(router.Group("/api/v1"))

	endpoints := []struct {
		name   string
		method string
		target string
	}{
		{
			name:   "metadata",
			method: http.MethodGet,
			target: "/api/v1/media/entries/snapshots/cam-01/2026-01-01/evt-1.jpg",
		},
		{
			name:   "content",
			method: http.MethodGet,
			target: "/api/v1/media/content/recordings/cam-01/2026-01-01/10-00-00.mp4",
		},
	}

	for _, endpoint := range endpoints {
		t.Run(endpoint.name, func(t *testing.T) {
			recorder := doRequest(router, endpoint.method, endpoint.target, nil)
			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503, got %d (%s)", recorder.Code, recorder.Body.String())
			}

			var envelope errorEnvelope
			if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode envelope: %v (%s)", err, recorder.Body.String())
			}
			if envelope.Code != "MEDIA_ROOT_UNAVAILABLE" {
				t.Fatalf("expected MEDIA_ROOT_UNAVAILABLE, got %q", envelope.Code)
			}
		})
	}

	if inspector.inspectCalls.Load() == 0 {
		t.Fatal("expected the device inspection to run on the read path")
	}
}
