package filestore

import "testing"

// TestContentTypeForKey pins the extension table both writers and readers rely
// on. `.svg` stays image/svg+xml because spatial base maps are legitimately SVG
// assets; the media read surface does not inherit this table blindly — it applies
// its own inline allowlist and forces everything else to application/octet-stream.
func TestContentTypeForKey(t *testing.T) {
	cases := []struct {
		key  string
		want string
	}{
		{key: "snapshots/cam/01.jpg", want: "image/jpeg"},
		{key: "snapshots/cam/01.JPEG", want: "image/jpeg"},
		{key: "snapshots/cam/01.png", want: "image/png"},
		{key: "snapshots/cam/01.webp", want: "image/webp"},
		{key: "recordings/cam/01.mp4", want: "video/mp4"},
		{key: "maps/01J8Z.svg", want: "image/svg+xml"},
		{key: "exports/README", want: "application/octet-stream"},
		{key: "exports/archive.zip", want: "application/octet-stream"},
	}

	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			if got := ContentTypeForKey(tc.key); got != tc.want {
				t.Errorf("ContentTypeForKey(%q) = %q, want %q", tc.key, got, tc.want)
			}
		})
	}
}
