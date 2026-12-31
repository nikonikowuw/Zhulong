// Package status collects a bounded, sanitized operational snapshot of the host
// and evaluates deterministic degradation reasons without depending on business modules.
package status

import (
	"context"
	"math"
	"runtime"
	"strings"
	"time"
)

// DefaultCollectTimeout bounds one snapshot collection across all subsystems.
const DefaultCollectTimeout = 200 * time.Millisecond

// IdentitySource provides the device identity string.
type IdentitySource interface {
	DeviceID() string
}

// HardwareMetrics holds the host telemetry fields exposed in operational status.
type HardwareMetrics struct {
	Arch              string
	UptimeSeconds     uint64
	CPUUsagePercent   float64
	MemoryUsedPercent float64
	NPUSupported      bool
	NPULoadPercent    float64
	MaxTemperatureC   float64
}

// HardwareSource supplies sanitized host hardware metrics.
type HardwareSource interface {
	HardwareMetrics(ctx context.Context) (HardwareMetrics, error)
}

// StorageHealth holds the storage telemetry fields relevant to host readiness.
type StorageHealth struct {
	Status       string
	CanWrite     bool
	Halted       bool
	UsagePercent int
	FreeMB       int64
}

// StorageSource supplies storage health and write-gate state.
type StorageSource interface {
	StorageHealth(ctx context.Context) (StorageHealth, error)
	CanWrite() bool
}

// CameraSummary holds aggregate camera counts.
type CameraSummary struct {
	Enabled  int
	Online   int
	Offline  int
	Degraded int
}

// CameraSource supplies aggregate camera health counts.
type CameraSource interface {
	CameraSummary() CameraSummary
}

// RunnerSource supplies live algorithm runner counts and per-ID states.
type RunnerSource interface {
	SummaryCounts() (active, failed int)
	IsFailed(id string) bool
}

// AlgorithmSource lists persisted algorithm IDs that are currently in crash-loop state.
type AlgorithmSource interface {
	CrashLoopAlgorithmIDs(ctx context.Context) ([]string, error)
}

// TaskSource counts enabled analysis tasks.
type TaskSource interface {
	CountEnabledTasks(ctx context.Context) (int, error)
}

// DecodeMetrics holds decoder readiness and session counts.
type DecodeMetrics struct {
	HardwareAvailable bool
	ActiveSessions    int
	MaxSessions       int
}

// DecodeSource supplies decoder readiness and utilization metrics.
type DecodeSource interface {
	Ready() bool
	DecodeMetrics() (DecodeMetrics, error)
}

// LogSource supplies log sink error state and dropped entry count.
type LogSource interface {
	Health() (error, uint64)
}

// Config configures a Collector.
type Config struct {
	Identity              IdentitySource
	Hardware              HardwareSource
	Storage               StorageSource
	Cameras               CameraSource
	Runners               RunnerSource
	Algorithms            AlgorithmSource
	Tasks                 TaskSource
	Decode                DecodeSource
	LogSink               LogSource
	DecodeBackend         string
	AllowSoftwareFallback bool
	PublicBaseURL         string
	CollectTimeout        time.Duration
}

// Snapshot is the authoritative, sanitized host operational status snapshot.
type Snapshot struct {
	DeviceID          string
	ReportedAt        time.Time
	Status            string
	Reasons           []string
	Arch              string
	UptimeSeconds     uint64
	PublicBaseURL     string
	CPUUsagePercent   float64
	MemoryUsedPercent float64
	NPUSupported      bool
	NPULoadPercent    float64
	MaxTemperatureC   float64
	StorageStatus     string
	StorageWritable   bool
	StorageUsedPct    int
	StorageFreeMB     int64
	Cameras           CameraSummary
	EnabledTasks      int
	RunnersActive     int
	RunnersFailed     int
	DecodeBackend     string
	DecodeHWAvailable bool
	DecodeActive      int
	DecodeMax         int
}

// Collector gathers operational snapshots from narrow subsystem interfaces.
type Collector struct {
	cfg Config
}

// NewCollector constructs a Collector with the given sources and policy config.
func NewCollector(cfg Config) *Collector {
	if cfg.CollectTimeout <= 0 {
		cfg.CollectTimeout = DefaultCollectTimeout
	}
	return &Collector{cfg: cfg}
}

// Collect gathers a sanitized snapshot within the configured collection timeout.
// Degradation reasons follow the deterministic order:
// storage_unavailable -> camera_offline -> runner_failed -> decode_degraded -> log_degraded.
func (c *Collector) Collect(ctx context.Context) Snapshot {
	timeout := c.cfg.CollectTimeout
	if timeout <= 0 {
		timeout = DefaultCollectTimeout
	}
	collectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	decodeBackend := strings.ToLower(strings.TrimSpace(c.cfg.DecodeBackend))
	if decodeBackend == "" {
		decodeBackend = "auto"
	}

	out := Snapshot{
		ReportedAt:      time.Now().UTC(),
		Status:          "ready",
		Reasons:         []string{},
		Arch:            runtime.GOARCH,
		PublicBaseURL:   strings.TrimSpace(c.cfg.PublicBaseURL),
		StorageStatus:   "healthy",
		StorageWritable: true,
		DecodeBackend:   decodeBackend,
	}

	if c.cfg.Identity != nil {
		out.DeviceID = strings.TrimSpace(c.cfg.Identity.DeviceID())
	}

	c.collectHardware(collectCtx, &out)
	storageDegraded := c.collectStorage(collectCtx, &out)

	if c.cfg.Cameras != nil {
		out.Cameras = c.cfg.Cameras.CameraSummary()
	}
	if c.cfg.Tasks != nil {
		if cnt, err := c.cfg.Tasks.CountEnabledTasks(collectCtx); err == nil {
			out.EnabledTasks = cnt
		}
	}

	c.collectRunners(collectCtx, &out)
	decodeDegraded := c.collectDecode(decodeBackend, &out)
	logDegraded := c.isLogDegraded()

	if storageDegraded {
		out.Reasons = append(out.Reasons, "storage_unavailable")
	}
	if out.Cameras.Offline > 0 {
		out.Reasons = append(out.Reasons, "camera_offline")
	}
	if out.RunnersFailed > 0 {
		out.Reasons = append(out.Reasons, "runner_failed")
	}
	if decodeDegraded {
		out.Reasons = append(out.Reasons, "decode_degraded")
	}
	if logDegraded {
		out.Reasons = append(out.Reasons, "log_degraded")
	}

	if len(out.Reasons) > 0 {
		out.Status = "degraded"
	}
	return out
}

func (c *Collector) collectHardware(ctx context.Context, out *Snapshot) {
	if c.cfg.Hardware == nil {
		return
	}
	hw, err := c.cfg.Hardware.HardwareMetrics(ctx)
	if err != nil {
		return
	}
	if arch := strings.TrimSpace(hw.Arch); arch != "" {
		out.Arch = arch
	}
	out.UptimeSeconds = hw.UptimeSeconds
	out.CPUUsagePercent = round1Finite(hw.CPUUsagePercent)
	out.MemoryUsedPercent = round1Finite(hw.MemoryUsedPercent)
	out.NPUSupported = hw.NPUSupported
	out.NPULoadPercent = round1Finite(hw.NPULoadPercent)
	out.MaxTemperatureC = round1Finite(hw.MaxTemperatureC)
}

func (c *Collector) collectStorage(ctx context.Context, out *Snapshot) bool {
	if c.cfg.Storage == nil {
		return false
	}

	out.StorageWritable = c.cfg.Storage.CanWrite()
	st, err := c.cfg.Storage.StorageHealth(ctx)
	if err != nil {
		out.StorageStatus = "error"
		out.StorageWritable = false
		return true
	}

	out.StorageStatus = st.Status
	out.StorageWritable = st.CanWrite && out.StorageWritable
	out.StorageUsedPct = st.UsagePercent
	out.StorageFreeMB = st.FreeMB

	return !out.StorageWritable || st.Halted
}

func (c *Collector) collectRunners(ctx context.Context, out *Snapshot) {
	if c.cfg.Runners != nil {
		out.RunnersActive, out.RunnersFailed = c.cfg.Runners.SummaryCounts()
	}
	if c.cfg.Algorithms == nil {
		return
	}
	ids, err := c.cfg.Algorithms.CrashLoopAlgorithmIDs(ctx)
	if err != nil {
		return
	}
	for _, id := range ids {
		if c.cfg.Runners != nil && c.cfg.Runners.IsFailed(id) {
			continue
		}
		out.RunnersFailed++
	}
}

func (c *Collector) collectDecode(decodeBackend string, out *Snapshot) bool {
	if c.cfg.Decode == nil {
		return false
	}
	if !c.cfg.Decode.Ready() {
		return true
	}
	stats, err := c.cfg.Decode.DecodeMetrics()
	if err != nil {
		return true
	}

	out.DecodeHWAvailable = stats.HardwareAvailable
	out.DecodeActive = stats.ActiveSessions
	out.DecodeMax = stats.MaxSessions

	requiresHardware := decodeBackend == "mpp" || decodeBackend == "ascend" || !c.cfg.AllowSoftwareFallback
	return requiresHardware && !stats.HardwareAvailable
}

func (c *Collector) isLogDegraded() bool {
	if c.cfg.LogSink == nil {
		return false
	}
	sinkErr, dropped := c.cfg.LogSink.Health()
	return sinkErr != nil || dropped > 0
}

func round1Finite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return math.Round(v*10) / 10
}
