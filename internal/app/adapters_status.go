package app

// Northbound device status source adapters and payload projections.

import (
	"context"
	"errors"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/engine"
	hoststatus "github.com/nikonikowuw/Zhulong/internal/host/status"
	"github.com/nikonikowuw/Zhulong/internal/host/systeminfo"
	"github.com/nikonikowuw/Zhulong/internal/modules/alertpush"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/openapi"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
)

type statusHardwareSource interface {
	GetHardwareStatus(ctx context.Context) (*systeminfo.SystemHardwareResponse, error)
}

type statusStorageSource interface {
	GetStatus(ctx context.Context) (*storage.StorageStatus, error)
	CanWrite() bool
}

type statusCameraSource interface {
	HealthSummary() camera.CameraHealthSummary
}

type statusRunnerSource interface {
	SummaryCounts() (active, failed int)
	GetStatus(id string) string
}

type statusAlgorithmSource interface {
	ListAlgorithms(ctx context.Context) ([]algorithm.Algorithm, error)
}

type statusDecodeSource interface {
	Ready() bool
	GetDecodeStats() (engine.DecodeStats, error)
}

type statusHardwareAdapter struct{ src statusHardwareSource }

func (a statusHardwareAdapter) HardwareMetrics(ctx context.Context) (hoststatus.HardwareMetrics, error) {
	hw, err := a.src.GetHardwareStatus(ctx)
	if err != nil {
		return hoststatus.HardwareMetrics{}, err
	}
	if hw == nil {
		return hoststatus.HardwareMetrics{}, errors.New("hardware status is nil")
	}
	hottest := max(hw.CPU.Temperature, hw.Heterogeneous.NPU.Temperature)
	for _, z := range hw.Heterogeneous.Temperatures {
		hottest = max(hottest, z.Temperature)
	}
	return hoststatus.HardwareMetrics{
		Arch:              hw.Host.Arch,
		UptimeSeconds:     hw.Host.UptimeSeconds,
		CPUUsagePercent:   hw.CPU.UsagePercent,
		MemoryUsedPercent: hw.Memory.UsedPercent,
		NPUSupported:      hw.Heterogeneous.NPU.Supported,
		NPULoadPercent:    hw.Heterogeneous.NPU.LoadPercent,
		MaxTemperatureC:   hottest,
	}, nil
}

type statusStorageAdapter struct{ src statusStorageSource }

func (a statusStorageAdapter) StorageHealth(ctx context.Context) (hoststatus.StorageHealth, error) {
	st, err := a.src.GetStatus(ctx)
	if err != nil {
		return hoststatus.StorageHealth{}, err
	}
	if st == nil {
		return hoststatus.StorageHealth{}, errors.New("storage status is nil")
	}
	return hoststatus.StorageHealth{
		Status:       string(st.Status),
		CanWrite:     st.CanWrite,
		Halted:       st.Status == storage.StatusEmergencyStopped || st.Status == storage.StatusError,
		UsagePercent: st.UsagePercent,
		FreeMB:       int64(st.FreeBytes / (1024 * 1024)),
	}, nil
}

func (a statusStorageAdapter) CanWrite() bool { return a.src.CanWrite() }

type statusCameraAdapter struct{ src statusCameraSource }

func (a statusCameraAdapter) CameraSummary() hoststatus.CameraSummary {
	s := a.src.HealthSummary()
	return hoststatus.CameraSummary{
		Enabled:  s.Enabled,
		Online:   s.Online,
		Offline:  s.Offline,
		Degraded: s.Degraded,
	}
}

type statusRunnerAdapter struct{ src statusRunnerSource }

func (a statusRunnerAdapter) SummaryCounts() (int, int) { return a.src.SummaryCounts() }
func (a statusRunnerAdapter) IsFailed(id string) bool {
	live := a.src.GetStatus(id)
	return live == algorunner.StatusCrashed || live == algorunner.StatusCrashLoop
}

type statusAlgorithmAdapter struct{ src statusAlgorithmSource }

func (a statusAlgorithmAdapter) CrashLoopAlgorithmIDs(ctx context.Context) ([]string, error) {
	list, err := a.src.ListAlgorithms(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, algo := range list {
		if algo.Status == algorithm.StatusCrashLoop {
			ids = append(ids, algo.ID)
		}
	}
	return ids, nil
}

type statusDecodeAdapter struct{ src statusDecodeSource }

func (a statusDecodeAdapter) Ready() bool { return a.src.Ready() }
func (a statusDecodeAdapter) DecodeMetrics() (hoststatus.DecodeMetrics, error) {
	stats, err := a.src.GetDecodeStats()
	if err != nil {
		return hoststatus.DecodeMetrics{}, err
	}
	return hoststatus.DecodeMetrics{
		HardwareAvailable: stats.HardwareAvailable,
		ActiveSessions:    stats.ActiveSessions,
		MaxSessions:       stats.MaxSessions,
	}, nil
}

// statusSnapshotAdapter projects one authoritative hoststatus.Snapshot into both
// alertpush's snake_case HeartbeatSnapshot and openapi's camelCase DeviceStatusResponse.
type statusSnapshotAdapter struct {
	collector *hoststatus.Collector
}

func (a *statusSnapshotAdapter) Snapshot(ctx context.Context) alertpush.HeartbeatSnapshot {
	raw := a.collector.Collect(ctx)
	return alertpush.HeartbeatSnapshot{
		ReportedAt: raw.ReportedAt,
		Status:     raw.Status,
		Reasons:    raw.Reasons,
		Host: alertpush.HeartbeatHostPayload{
			Arch:          raw.Arch,
			UptimeSeconds: raw.UptimeSeconds,
			PublicBaseURL: raw.PublicBaseURL,
		},
		Resources: alertpush.HeartbeatResourcesPayload{
			CPUUsagePercent:   raw.CPUUsagePercent,
			MemoryUsedPercent: raw.MemoryUsedPercent,
			NPUSupported:      raw.NPUSupported,
			NPULoadPercent:    raw.NPULoadPercent,
			MaxTemperatureC:   raw.MaxTemperatureC,
		},
		Storage: alertpush.HeartbeatStoragePayload{
			Status:      raw.StorageStatus,
			Writable:    raw.StorageWritable,
			UsedPercent: raw.StorageUsedPct,
			FreeMB:      raw.StorageFreeMB,
		},
		Workload: alertpush.HeartbeatWorkloadPayload{
			Cameras: alertpush.HeartbeatCamerasPayload{
				Enabled:  raw.Cameras.Enabled,
				Online:   raw.Cameras.Online,
				Offline:  raw.Cameras.Offline,
				Degraded: raw.Cameras.Degraded,
			},
			Tasks: alertpush.HeartbeatTasksPayload{
				Enabled: raw.EnabledTasks,
			},
			Runners: alertpush.HeartbeatRunnersPayload{
				Active: raw.RunnersActive,
				Failed: raw.RunnersFailed,
			},
			Decode: alertpush.HeartbeatDecodePayload{
				Backend:           raw.DecodeBackend,
				HardwareAvailable: raw.DecodeHWAvailable,
				ActiveSessions:    raw.DecodeActive,
				MaxSessions:       raw.DecodeMax,
			},
		},
	}
}

func (a *statusSnapshotAdapter) DeviceStatus(
	ctx context.Context,
) (openapi.DeviceStatusResponse, error) {
	raw := a.collector.Collect(ctx)
	return openapi.DeviceStatusResponse{
		DeviceID:   raw.DeviceID,
		ReportedAt: raw.ReportedAt,
		Status:     raw.Status,
		Reasons:    raw.Reasons,
		Host: openapi.DeviceHostInfo{
			Arch:          raw.Arch,
			UptimeSeconds: raw.UptimeSeconds,
			PublicBaseURL: raw.PublicBaseURL,
		},
		Resources: openapi.DeviceResourcesInfo{
			CPUUsagePercent:   raw.CPUUsagePercent,
			MemoryUsedPercent: raw.MemoryUsedPercent,
			NPUSupported:      raw.NPUSupported,
			NPULoadPercent:    raw.NPULoadPercent,
			MaxTemperatureC:   raw.MaxTemperatureC,
		},
		Storage: openapi.DeviceStorageInfo{
			Status:      raw.StorageStatus,
			Writable:    raw.StorageWritable,
			UsedPercent: raw.StorageUsedPct,
			FreeMB:      raw.StorageFreeMB,
		},
		Workload: openapi.DeviceWorkloadInfo{
			Cameras: openapi.DeviceCamerasSummaryInfo{
				Enabled:  raw.Cameras.Enabled,
				Online:   raw.Cameras.Online,
				Offline:  raw.Cameras.Offline,
				Degraded: raw.Cameras.Degraded,
			},
			Tasks: openapi.DeviceTasksSummaryInfo{
				Enabled: raw.EnabledTasks,
			},
			Runners: openapi.DeviceRunnersSummaryInfo{
				Active: raw.RunnersActive,
				Failed: raw.RunnersFailed,
			},
			Decode: openapi.DeviceDecodeSummaryInfo{
				Backend:           raw.DecodeBackend,
				HardwareAvailable: raw.DecodeHWAvailable,
				ActiveSessions:    raw.DecodeActive,
				MaxSessions:       raw.DecodeMax,
			},
		},
	}, nil
}
