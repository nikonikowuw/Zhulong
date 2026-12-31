package mediafile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// stubMountInspector supplies synthetic kernel mount telemetry so the
// fallthrough decision can be exercised on any host, and counts inspections so
// tests can prove a single handle costs one inspection, not one per request.
type stubMountInspector struct {
	inspectCalls atomic.Int64

	telemetry  filestore.MountTelemetry
	inspectErr error
	rootDev    uint64
	rootErr    error
}

func (i *stubMountInspector) InspectMount(string) (filestore.MountTelemetry, error) {
	i.inspectCalls.Add(1)
	if i.inspectErr != nil {
		return filestore.MountTelemetry{}, i.inspectErr
	}
	return i.telemetry, nil
}

func (i *stubMountInspector) RootDeviceID() (uint64, error) {
	if i.rootErr != nil {
		return 0, i.rootErr
	}
	return i.rootDev, nil
}

// newFixtureService binds a Service to a real LocalDriver rooted at the fixture,
// which is exactly the shape internal/app wires through the shared Manager.
func newFixtureService(
	t *testing.T,
	root string,
	inspector filestore.MountInspector,
) *Service {
	t.Helper()

	driver := filestore.NewLocalDriver(filestore.LocalConfig{
		RootDir:   root,
		Inspector: inspector,
	})
	t.Cleanup(func() {
		if err := driver.Close(); err != nil {
			t.Errorf("close fixture driver: %v", err)
		}
	})
	return NewServiceWithStore(StoreOptions{Store: driver})
}

func TestService_GetEntryReturnsMetadata(t *testing.T) {
	fixture := newFixtureRoot(t)
	svc := newFixtureService(t, fixture.path, nil)

	entry, err := svc.GetEntry(context.Background(), "snapshots/cam-01/2026-01-01/evt-1.jpg")
	if err != nil {
		t.Fatalf("GetEntry: %v", err)
	}

	if entry.Path != "snapshots/cam-01/2026-01-01/evt-1.jpg" {
		t.Errorf("unexpected path %q", entry.Path)
	}
	if entry.Name != "evt-1.jpg" {
		t.Errorf("unexpected name %q", entry.Name)
	}
	if entry.SizeBytes != int64(len("snapshot-bytes")) {
		t.Errorf("unexpected size %d", entry.SizeBytes)
	}
	if entry.ModifiedAt.IsZero() {
		t.Error("expected a modification time")
	}
	if entry.ModifiedAt.Location().String() != "UTC" {
		t.Errorf("expected UTC modification time, got %s", entry.ModifiedAt.Location())
	}
}

func TestService_RejectsDirectoryAsNotAFile(t *testing.T) {
	fixture := newFixtureRoot(t)
	svc := newFixtureService(t, fixture.path, nil)

	_, err := svc.GetEntry(context.Background(), "recordings/cam-01")
	assertAppErrorCode(
		t,
		err,
		"MEDIA_NOT_A_FILE",
		apperr.KindInvalid,
	)

	file, _, err := svc.OpenContent(context.Background(), "recordings/cam-01")
	if file != nil {
		closeReadSeekCloser(file)
	}
	assertAppErrorCode(
		t,
		err,
		"MEDIA_NOT_A_FILE",
		apperr.KindInvalid,
	)
}

func TestService_OpenContentReturnsSeekableFile(t *testing.T) {
	fixture := newFixtureRoot(t)
	svc := newFixtureService(t, fixture.path, nil)

	file, info, err := svc.OpenContent(context.Background(), "exports/task-1.mp4")
	if err != nil {
		t.Fatalf("OpenContent: %v", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			t.Errorf("close opened stream: %v", closeErr)
		}
	}()

	if info.SizeBytes <= 0 {
		t.Fatalf("expected non-empty regular file, got %+v", info)
	}
	// ServeContent needs a ReadSeeker; a driver that returned a non-seekable
	// stream would break range support.
	if _, err := file.Seek(3, 0); err != nil {
		t.Fatalf("expected a seekable file: %v", err)
	}
	buf := make([]byte, 3)
	if _, err := file.Read(buf); err != nil {
		t.Fatalf("read after seek: %v", err)
	}
	if string(buf) != "ort" {
		t.Errorf("expected %q after seeking to 3, got %q", "ort", string(buf))
	}
}

// TestService_MissingStoreIsUnavailable pins the wiring-fault contract: a
// Service constructed without a store answers 503 instead of panicking or
// silently inventing a local root.
func TestService_MissingStoreIsUnavailable(t *testing.T) {
	svc := NewServiceWithStore(StoreOptions{})

	_, err := svc.GetEntry(context.Background(), "exports/task-1.mp4")
	assertAppErrorCode(
		t,
		err,
		"MEDIA_ROOT_UNAVAILABLE",
		apperr.KindUnavailable,
	)

	_, _, err = svc.OpenContent(context.Background(), "exports/task-1.mp4")
	assertAppErrorCode(
		t,
		err,
		"MEDIA_ROOT_UNAVAILABLE",
		apperr.KindUnavailable,
	)
}

// TestService_FallthroughCheckIsNotOnTheRequestPath verifies that mount
// telemetry is consulted when the root handle is built and not per request. A
// single video preview issues tens to hundreds of range requests, and each
// inspection reads /proc/mounts.
func TestService_FallthroughCheckIsNotOnTheRequestPath(t *testing.T) {
	if !deviceTelemetryIsReal {
		t.Skip("fallthrough detection requires real kernel filesystem telemetry (Linux only)")
	}

	fixture := newFixtureRoot(t)
	// Telemetry stays internally consistent (external disk still mounted) so the
	// construction check passes; only the call count is under test.
	// DeviceID differs from RootDeviceID: that is the "external disk still
	// mounted" shape, which the construction check accepts.
	inspector := &stubMountInspector{
		telemetry: filestore.MountTelemetry{DeviceID: 200},
		rootDev:   201,
	}
	svc := newFixtureService(t, fixture.path, inspector)

	const requests = 25
	for i := range requests {
		if _, _, err := svc.OpenContent(context.Background(), "exports/task-1.mp4"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}

	if got := inspector.inspectCalls.Load(); got != 1 {
		t.Errorf("expected exactly 1 filesystem inspection for %d requests, got %d", requests, got)
	}
}

// TestService_ReadOnlyVolumeStillServesReads pins the distinction the design
// turns on: running out of space or losing write permission stops writes, but
// the operator must still be able to review evidence already on disk.
func TestService_ReadOnlyVolumeStillServesReads(t *testing.T) {
	fixture := newFixtureRoot(t)
	inspector := &stubMountInspector{
		telemetry: filestore.MountTelemetry{DeviceID: 300, IsReadOnly: true},
		rootDev:   301,
	}
	svc := newFixtureService(t, fixture.path, inspector)

	if _, err := svc.GetEntry(context.Background(), "exports/task-1.mp4"); err != nil {
		t.Fatalf("a read-only volume must not block reads, got %v", err)
	}
	if _, _, err := svc.OpenContent(context.Background(), "exports/task-1.mp4"); err != nil {
		t.Fatalf("a read-only volume must not block content reads, got %v", err)
	}
}

func TestService_HotSwitchUsesTheNewRoot(t *testing.T) {
	first := newFixtureRoot(t)
	second := t.TempDir()
	writeFixtureFile(
		t,
		second,
		"exports/other.mp4",
		"second-root-bytes",
	)

	mgr := filestore.NewManager(filestore.ManagerConfig{
		Local: filestore.LocalConfig{RootDir: first.path},
	})
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	svc := NewServiceWithStore(StoreOptions{Store: mgr})

	if _, err := svc.GetEntry(context.Background(), "exports/task-1.mp4"); err != nil {
		t.Fatalf("first root: %v", err)
	}

	if err := mgr.ConfigureLocal(filestore.LocalConfig{RootDir: second}); err != nil {
		t.Fatalf("configure local root: %v", err)
	}

	// The old root's files are no longer reachable: the switch is a pointer
	// swap, not a migration.
	_, err := svc.GetEntry(context.Background(), "exports/task-1.mp4")
	assertAppErrorCode(
		t,
		err,
		"MEDIA_ENTRY_NOT_FOUND",
		apperr.KindNotFound,
	)

	if _, err := svc.GetEntry(context.Background(), "exports/other.mp4"); err != nil {
		t.Fatalf("second root: %v", err)
	}
}

// TestService_ConcurrentOpenDuringHotSwitch exercises the manager swap under
// -race: readers must never observe a half-installed slot, and an already
// opened file must survive the switch.
func TestService_ConcurrentOpenDuringHotSwitch(t *testing.T) {
	roots := make([]string, 4)
	for i := range roots {
		roots[i] = t.TempDir()
		writeFixtureFile(
			t,
			roots[i],
			"exports/task-1.mp4",
			"0123456789abcdef",
		)
	}

	mgr := filestore.NewManager(filestore.ManagerConfig{
		Local: filestore.LocalConfig{RootDir: roots[0]},
	})
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	svc := NewServiceWithStore(StoreOptions{Store: mgr})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				file, _, err := svc.OpenContent(ctx, "exports/task-1.mp4")
				if err != nil {
					continue
				}
				buf := make([]byte, 8)
				if _, err := file.Read(buf); err != nil {
					t.Errorf("read while switching roots: %v", err)
				}
				closeReadSeekCloser(file)
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ctx.Err() == nil; i++ {
			cfg := filestore.LocalConfig{RootDir: roots[i%len(roots)]}
			if err := mgr.ConfigureLocal(cfg); err != nil {
				t.Errorf("configure local root: %v", err)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ctx.Err() == nil && i < 200; i++ {
			if _, err := svc.GetRootInfo(ctx); err != nil {
				// Root info may transiently fail during rapid hot-switches; the
				// race detector is the assertion here.
				continue
			}
		}
	}()

	// Let the goroutines interleave, then stop them.
	for i := range 50 {
		cfg := filestore.LocalConfig{RootDir: roots[i%len(roots)]}
		if err := mgr.ConfigureLocal(cfg); err != nil {
			t.Fatalf("configure local root: %v", err)
		}
	}
	cancel()
	wg.Wait()
}

func TestService_GetRootInfoReportsDirectories(t *testing.T) {
	fixture := newFixtureRoot(t)
	// Remove one subdirectory to prove the report reflects reality.
	if err := os.RemoveAll(filepath.Join(fixture.path, "exports")); err != nil {
		t.Fatalf("remove exports: %v", err)
	}

	inspector := &stubMountInspector{
		telemetry: filestore.MountTelemetry{
			DeviceID:   777,
			MountPoint: "/mnt/media",
			FSType:     "ext4",
		},
		rootDev: 555,
	}
	svc := newFixtureService(t, fixture.path, inspector)

	info, err := svc.GetRootInfo(context.Background())
	if err != nil {
		t.Fatalf("GetRootInfo: %v", err)
	}

	// Directory presence comes from stat calls on the three known names, so it
	// is reported identically on every platform.
	if !info.Available {
		t.Error("expected the media root to be available")
	}
	if !info.Directories.Recordings || !info.Directories.Snapshots {
		t.Errorf("expected recordings and snapshots to exist, got %+v", info.Directories)
	}
	if info.Directories.Exports {
		t.Error("expected exports to be reported as missing after removal")
	}

	if !deviceTelemetryIsReal {
		return
	}
	if info.DeviceID != 777 || info.RootDevice != 555 {
		t.Errorf("unexpected device identity: %+v", info)
	}
	if !info.IsExternal {
		t.Error("expected the disk to be reported as external")
	}
	if info.MountPoint != "/mnt/media" || info.FSType != "ext4" {
		t.Errorf("unexpected mount details: %+v", info)
	}
}

func TestService_GetRootInfoReportsUnavailableOnInspectorFailure(t *testing.T) {
	if !deviceTelemetryIsReal {
		t.Skip("mount telemetry requires Linux kernel support")
	}

	fixture := newFixtureRoot(t)
	inspector := &stubMountInspector{inspectErr: errors.New("statfs failed")}
	svc := newFixtureService(t, fixture.path, inspector)

	info, err := svc.GetRootInfo(context.Background())
	if err != nil {
		t.Fatalf("GetRootInfo must not fail the request: %v", err)
	}
	if info.Available {
		t.Error("expected an unavailable root to be reported as such")
	}
}

func TestService_ConcurrentGetEntryIsRaceFree(t *testing.T) {
	fixture := newFixtureRoot(t)
	svc := newFixtureService(t, fixture.path, nil)

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := "exports/task-1.mp4"
			if _, err := svc.GetEntry(context.Background(), path); err != nil {
				t.Errorf("goroutine %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
}

func assertAppErrorCode(
	t *testing.T,
	err error,
	code string,
	kind apperr.Kind,
) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", code)
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *apperr.Error, got %T: %v", err, err)
	}
	if appErr.Code != code {
		t.Errorf("expected code %s, got %s (%v)", code, appErr.Code, err)
	}
	if appErr.Kind != kind {
		t.Errorf("expected kind %v for %s, got %v", kind, code, appErr.Kind)
	}
}
