package app

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// TestNewRegistersAllRouteGroups pins the assembled HTTP surface. The explicit
// route slices replaced the former Fx value groups, so a registrar dropped from
// New must fail here rather than at runtime.
func TestNewRegistersAllRouteGroups(t *testing.T) {
	restoreLogger := zap.ReplaceGlobals(zap.NewNop())
	defer restoreLogger()

	config := DefaultConfig()
	config.DataDir = t.TempDir()
	config.ConfigPath = ""
	// Keep assembly quiet; the baseline test is about route counts, not logs.
	config.Logging.Level = "error"

	application, err := New(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// New does not start the host; Stop on an unstarted runtime is a no-op walk
	// that also releases the log sink.
	t.Cleanup(func() {
		if stopErr := application.runtime.Stop(context.Background()); stopErr != nil {
			t.Logf("runtime Stop cleanup: %v", stopErr)
		}
	})

	want := routeCounts{
		public:    4,
		protected: 15,
		upload:    3,
		openAPI:   1,
	}
	if application.routes != want {
		t.Fatalf("route groups = %+v, want %+v", application.routes, want)
	}
}
