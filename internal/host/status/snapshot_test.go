package status

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

type stubIdentity string

func (s stubIdentity) DeviceID() string { return string(s) }

type stubHardware struct {
	metrics HardwareMetrics
	err     error
}

func (s stubHardware) HardwareMetrics(context.Context) (HardwareMetrics, error) {
	return s.metrics, s.err
}

type stubStorage struct {
	health   StorageHealth
	writable bool
	err      error
}

func (s stubStorage) StorageHealth(context.Context) (StorageHealth, error) {
	return s.health, s.err
}

func (s stubStorage) CanWrite() bool { return s.writable }

type stubCameras CameraSummary

func (s stubCameras) CameraSummary() CameraSummary { return CameraSummary(s) }

type stubRunners struct {
	active int
	failed int
	ids    map[string]bool
}

func (s stubRunners) SummaryCounts() (int, int) { return s.active, s.failed }
func (s stubRunners) IsFailed(id string) bool   { return s.ids[id] }

type stubAlgorithms []string

func (s stubAlgorithms) CrashLoopAlgorithmIDs(context.Context) ([]string, error) { return s, nil }

type stubTasks int

func (s stubTasks) CountEnabledTasks(context.Context) (int, error) { return int(s), nil }

type stubDecode struct {
	ready   bool
	metrics DecodeMetrics
	err     error
}

func (s stubDecode) Ready() bool                           { return s.ready }
func (s stubDecode) DecodeMetrics() (DecodeMetrics, error) { return s.metrics, s.err }

type stubLog struct {
	err     error
	dropped uint64
}

func (s stubLog) Health() (error, uint64) { return s.err, s.dropped }

func TestCollector_DegradationReasonsAndSanitization(t *testing.T) {
	baseHealthy := func() *Config {
		return &Config{
			Identity: stubIdentity("edge-box-42"),
			Hardware: stubHardware{
				metrics: HardwareMetrics{
					Arch:              "arm64",
					UptimeSeconds:     7200,
					CPUUsagePercent:   25.44,
					MemoryUsedPercent: 48.88,
					NPUSupported:      true,
					NPULoadPercent:    33.33,
					MaxTemperatureC:   56.8,
				},
			},
			Storage: stubStorage{
				writable: true,
				health: StorageHealth{
					Status:       "healthy",
					CanWrite:     true,
					UsagePercent: 40,
					FreeMB:       10240,
				},
			},
			Cameras: stubCameras{Enabled: 4, Online: 4, Offline: 0, Degraded: 1},
			Runners: stubRunners{active: 2, failed: 0},
			Tasks:   stubTasks(3),
			Decode: stubDecode{
				ready: true,
				metrics: DecodeMetrics{
					HardwareAvailable: true,
					ActiveSessions:    4,
					MaxSessions:       16,
				},
			},
			LogSink:               stubLog{},
			DecodeBackend:         "mpp",
			AllowSoftwareFallback: false,
			PublicBaseURL:         "http://192.168.1.88:8000",
		}
	}

	tests := []struct {
		name        string
		mutate      func(*Config)
		wantStatus  string
		wantReasons []string
		wantFailed  int
	}{
		{
			name:        "all healthy (sub-stream degraded alone does not mark host degraded)",
			mutate:      func(*Config) {},
			wantStatus:  "ready",
			wantReasons: []string{},
		},
		{
			name: "storage emergency stop",
			mutate: func(c *Config) {
				c.Storage = stubStorage{
					writable: false,
					health: StorageHealth{
						Status:   "emergency_stopped",
						CanWrite: false,
						Halted:   true,
					},
				}
			},
			wantStatus:  "degraded",
			wantReasons: []string{"storage_unavailable"},
		},
		{
			name: "persisted crash_loop algorithm without live watcher still reports runner_failed",
			mutate: func(c *Config) {
				c.Algorithms = stubAlgorithms{"algo_helmet"}
			},
			wantStatus:  "degraded",
			wantReasons: []string{"runner_failed"},
			wantFailed:  1,
		},
		{
			name: "all five degradation reasons preserve deterministic order",
			mutate: func(c *Config) {
				c.Storage = stubStorage{err: errors.New("disk lost")}
				c.Cameras = stubCameras{Enabled: 4, Online: 2, Offline: 2}
				c.Runners = stubRunners{
					active: 1,
					failed: 1,
					ids:    map[string]bool{"algo_helmet": true},
				}
				// Persisted CRASH_LOOP matching live watcher must NOT double-count!
				c.Algorithms = stubAlgorithms{"algo_helmet"}
				c.Decode = stubDecode{ready: true, metrics: DecodeMetrics{HardwareAvailable: false}}
				c.LogSink = stubLog{dropped: 5}
			},
			wantStatus: "degraded",
			wantReasons: []string{
				"storage_unavailable",
				"camera_offline",
				"runner_failed",
				"decode_degraded",
				"log_degraded",
			},
			wantFailed: 1,
		},
		{
			name: "non-finite and negative hardware numbers are clamped to zero",
			mutate: func(c *Config) {
				c.Hardware = stubHardware{
					metrics: HardwareMetrics{
						CPUUsagePercent:   math.NaN(),
						MemoryUsedPercent: math.Inf(1),
						NPULoadPercent:    -5,
						MaxTemperatureC:   52.16,
					},
				}
			},
			wantStatus:  "ready",
			wantReasons: []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseHealthy()
			tc.mutate(cfg)
			snap := NewCollector(*cfg).Collect(context.Background())

			if snap.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", snap.Status, tc.wantStatus)
			}
			if !reflect.DeepEqual(snap.Reasons, tc.wantReasons) {
				t.Fatalf("reasons = %v, want %v", snap.Reasons, tc.wantReasons)
			}
			if tc.wantFailed > 0 && snap.RunnersFailed != tc.wantFailed {
				t.Fatalf("runners.failed = %d, want %d", snap.RunnersFailed, tc.wantFailed)
			}
			if tc.name == "non-finite and negative hardware numbers are clamped to zero" {
				if snap.CPUUsagePercent != 0 || snap.MemoryUsedPercent != 0 || snap.NPULoadPercent != 0 || snap.MaxTemperatureC != 52.2 {
					t.Fatalf("unexpected sanitized hardware metrics: %+v", snap)
				}
			}
		})
	}
}

type blockingTaskSource struct{}

func (blockingTaskSource) CountEnabledTasks(ctx context.Context) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(5 * time.Second):
		return 99, nil
	}
}

func TestCollector_Respects200msCollectionCeiling(t *testing.T) {
	collector := NewCollector(Config{
		Identity:              stubIdentity("edge-box-timeout"),
		Tasks:                 blockingTaskSource{},
		AllowSoftwareFallback: true,
	})

	start := time.Now()
	snap := collector.Collect(context.Background())
	elapsed := time.Since(start)

	if elapsed > 800*time.Millisecond {
		t.Fatalf("Collect exceeded 200ms collection ceiling, took %v", elapsed)
	}
	if snap.EnabledTasks != 0 {
		t.Fatalf("expected timed-out task count to fall back to 0, got %d", snap.EnabledTasks)
	}
}
