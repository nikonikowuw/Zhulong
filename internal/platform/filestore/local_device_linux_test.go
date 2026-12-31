//go:build linux

package filestore

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
)

// stubDeviceFileInfo is a minimal fs.FileInfo whose Sys() supplies the st_dev
// value the platform device check reads, so the mismatch branch is provable
// without unmounting a real filesystem in a test.
type stubDeviceFileInfo struct {
	stat syscall.Stat_t
}

func (s stubDeviceFileInfo) Name() string       { return "media.jpg" }
func (s stubDeviceFileInfo) Size() int64        { return 1 }
func (s stubDeviceFileInfo) Mode() fs.FileMode  { return 0o644 }
func (s stubDeviceFileInfo) ModTime() time.Time { return time.Time{} }
func (s stubDeviceFileInfo) IsDir() bool        { return false }
func (s stubDeviceFileInfo) Sys() any           { return &s.stat }

func infoWithDevice(dev uint64) fs.FileInfo {
	return stubDeviceFileInfo{stat: syscall.Stat_t{Dev: dev}}
}

func TestLocalDriver_DeviceVerify(t *testing.T) {
	const diskDev = uint64(200)

	handle := &localRootHandle{devID: diskDev, hasDev: true}

	t.Run("same device passes", func(t *testing.T) {
		fileInfo := infoWithDevice(diskDev)
		if dev, ok := deviceIDFromFileInfo(fileInfo); !ok || dev != diskDev {
			t.Fatalf("stub device = (%d, %v), want (%d, true)", dev, ok, diskDev)
		}
		if err := handle.verifyDevice(fileInfo); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	})

	t.Run("different device is a fallthrough", func(t *testing.T) {
		err := handle.verifyDevice(infoWithDevice(100))
		if err == nil {
			t.Fatal("expected MEDIA_ROOT_UNAVAILABLE, got nil")
		}
		var appErr *apperr.Error
		if !errors.As(err, &appErr) {
			t.Fatalf("expected *apperr.Error, got %T", err)
		}
		if appErr.Code != "MEDIA_ROOT_UNAVAILABLE" {
			t.Errorf("code = %q, want MEDIA_ROOT_UNAVAILABLE", appErr.Code)
		}
		if appErr.Kind != apperr.KindUnavailable {
			t.Errorf("kind = %v, want KindUnavailable", appErr.Kind)
		}
		if !errors.Is(err, ErrStoreUnavailable) {
			t.Errorf("expected cause ErrStoreUnavailable, got %v", err)
		}
	})
}

// TestLocalDriver_DeviceVerifyOverrideRootUsesItsOwnDevice proves the runtime
// device check is per root handle: a namespace override root keeps its own
// st_dev snapshot, so a healthy media root does not mask a disconnected
// faces/maps mount (and vice versa).
func TestLocalDriver_DeviceVerifyOverrideRootUsesItsOwnDevice(t *testing.T) {
	root := t.TempDir()
	facesDir := t.TempDir()

	realDev := realDeviceID(t, root)
	// The process root device is deliberately different from the real one, so the
	// synthetic telemetry decides the verdict rather than the host layout.
	inspector := &stubMountInspector{
		rootDev: realDev + 1,
		byPath: map[string]MountTelemetry{
			// Healthy: the mount resolves to the media root's own device.
			root: {DeviceID: realDev, MountPoint: "/mnt/media", FSType: "ext4"},
			// Fallen through: the faces mount now resolves to the system device.
			facesDir: {DeviceID: realDev + 1, MountPoint: "/mnt/faces", FSType: "ext4"},
		},
	}

	driver := NewLocalDriver(LocalConfig{
		RootDir:        root,
		Inspector:      inspector,
		NamespaceRoots: map[string]string{NamespaceFaces: facesDir},
	})
	t.Cleanup(func() {
		if err := driver.Close(); err != nil {
			t.Errorf("close driver: %v", err)
		}
	})

	ctx := context.Background()
	if err := driver.Put(ctx, "snapshots/cam-01/a.jpg", strings.NewReader("snapshot"), PutOptions{Size: 8}); err != nil {
		t.Fatalf("put snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(facesDir, "face.jpg"), []byte("face"), 0o644); err != nil {
		t.Fatalf("write face file: %v", err)
	}

	if _, _, err := driver.Open(ctx, "snapshots/cam-01/a.jpg"); err != nil {
		t.Fatalf("healthy root must still serve reads: %v", err)
	}

	_, _, err := driver.Open(ctx, "faces/face.jpg")
	if err == nil {
		t.Fatal("expected the fallen-through override root to be rejected")
	}
	if code := apperr.CodeOf(err); code != "MEDIA_ROOT_UNAVAILABLE" {
		t.Fatalf("code = %q, want MEDIA_ROOT_UNAVAILABLE", code)
	}
	if !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("expected cause ErrStoreUnavailable, got %v", err)
	}
}
