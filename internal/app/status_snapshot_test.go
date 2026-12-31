package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/engine"
	hoststatus "github.com/nikonikowuw/Zhulong/internal/host/status"
	"github.com/nikonikowuw/Zhulong/internal/host/systeminfo"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
)

type stubAppStatusHardware struct{}

func (stubAppStatusHardware) GetHardwareStatus(
	context.Context,
) (*systeminfo.SystemHardwareResponse, error) {
	return &systeminfo.SystemHardwareResponse{
		Host: systeminfo.HostInfo{Arch: "arm64", UptimeSeconds: 7200},
	}, nil
}

type stubAppStatusStorage struct{}

func (stubAppStatusStorage) GetStatus(context.Context) (*storage.StorageStatus, error) {
	return &storage.StorageStatus{
		MediaDirectory: "/mnt/secret-nvme/zhulong/media",
		MountPoint:     "/mnt/secret-nvme",
		Status:         storage.StatusHealthy,
		CanWrite:       true,
		UsagePercent:   40,
		FreeBytes:      10 * 1024 * 1024 * 1024,
	}, nil
}

func (stubAppStatusStorage) CanWrite() bool { return true }

type stubAppStatusCameras struct{}

func (stubAppStatusCameras) HealthSummary() camera.CameraHealthSummary {
	return camera.CameraHealthSummary{Enabled: 4, Online: 4}
}

type stubAppStatusDecode struct{}

func (stubAppStatusDecode) Ready() bool { return true }
func (stubAppStatusDecode) GetDecodeStats() (engine.DecodeStats, error) {
	return engine.DecodeStats{HardwareAvailable: true, ActiveSessions: 2, MaxSessions: 8}, nil
}

func TestStatusSnapshotAdapter_ProjectsAndSanitizesBothPayloads(t *testing.T) {
	adapter := &statusSnapshotAdapter{
		collector: hoststatus.NewCollector(hoststatus.Config{
			Hardware:      statusHardwareAdapter{src: stubAppStatusHardware{}},
			Storage:       statusStorageAdapter{src: stubAppStatusStorage{}},
			Cameras:       statusCameraAdapter{src: stubAppStatusCameras{}},
			Decode:        statusDecodeAdapter{src: stubAppStatusDecode{}},
			DecodeBackend: "mpp",
		}),
	}

	pushSnap := adapter.Snapshot(context.Background())
	pullResp, err := adapter.DeviceStatus(context.Background())
	if err != nil {
		t.Fatalf("DeviceStatus error: %v", err)
	}
	if pushSnap.Status != "ready" || pullResp.Status != "ready" {
		t.Fatalf("status mismatch: push=%q pull=%q", pushSnap.Status, pullResp.Status)
	}
	if pushSnap.Host.Arch != "arm64" || pullResp.Host.Arch != "arm64" {
		t.Fatalf("arch mismatch: push=%q pull=%q", pushSnap.Host.Arch, pullResp.Host.Arch)
	}
	if pushSnap.Storage.FreeMB != 10240 || pullResp.Storage.FreeMB != 10240 {
		t.Fatalf("freeMB mismatch: push=%d pull=%d", pushSnap.Storage.FreeMB, pullResp.Storage.FreeMB)
	}

	pushJSON, err := json.Marshal(pushSnap)
	if err != nil {
		t.Fatalf("marshal pushSnap: %v", err)
	}
	pullJSON, err := json.Marshal(pullResp)
	if err != nil {
		t.Fatalf("marshal pullResp: %v", err)
	}
	if strings.Contains(string(pushJSON), "/mnt/secret-nvme") || strings.Contains(string(pullJSON), "/mnt/secret-nvme") {
		t.Fatalf("host filesystem path leaked: push=%s pull=%s", pushJSON, pullJSON)
	}
}
