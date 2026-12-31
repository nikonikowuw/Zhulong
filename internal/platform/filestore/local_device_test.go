package filestore

import "testing"

// TestIsFallenThrough covers the one-shot construction check independently of
// the platform gate that decides whether real kernel telemetry is available,
// so the decision stays covered on every host.
func TestIsFallenThrough(t *testing.T) {
	const root = uint64(100)
	const disk = uint64(200)

	cases := []struct {
		name     string
		selfDev  uint64
		statsDev uint64
		rootDev  uint64
		want     bool
	}{
		{
			// The default configuration: the media root lives on the system
			// filesystem, so there is nothing to fall through to.
			name:    "media root on the system filesystem never falls through",
			selfDev: root, statsDev: root, rootDev: root,
			want: false,
		},
		{
			name:    "external disk still mounted resolves to its own device",
			selfDev: disk, statsDev: disk, rootDev: root,
			want: false,
		},
		{
			// The disk dropped off and the mount point now exposes the system
			// filesystem. Serving from here would read the wrong volume.
			name:    "external disk resolving to the system device has fallen through",
			selfDev: disk, statsDev: root, rootDev: root,
			want: true,
		},
		{
			name:    "a different external device is a swap, not a fallthrough",
			selfDev: disk, statsDev: disk + 1, rootDev: root,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isFallenThrough(tc.selfDev, tc.statsDev, tc.rootDev); got != tc.want {
				t.Errorf("isFallenThrough(%d, %d, %d) = %v, want %v",
					tc.selfDev, tc.statsDev, tc.rootDev, got, tc.want)
			}
		})
	}
}

// TestLocalRootHandleVerifyDeviceSkipped pins the two cases in which the
// per-read device check must stay silent: platforms without device identity and
// a nil stat result.
func TestLocalDriver_DeviceVerifySkipped(t *testing.T) {
	t.Run("handle without device identity allows every read", func(t *testing.T) {
		handle := &localRootHandle{devID: 10, hasDev: false}
		if err := handle.verifyDevice(nil); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	})

	t.Run("nil info is not a device change", func(t *testing.T) {
		handle := &localRootHandle{devID: 10, hasDev: true}
		if err := handle.verifyDevice(nil); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	})

	t.Run("nil handle never panics", func(t *testing.T) {
		var handle *localRootHandle
		if err := handle.verifyDevice(nil); err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}
	})
}
