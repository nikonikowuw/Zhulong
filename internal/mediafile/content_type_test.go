package mediafile

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// staticStore serves one fixed object with an operator-controlled content type,
// which is how a remote (S3) backend reports metadata that the local extension
// table cannot see.
type staticStore struct {
	content     []byte
	name        string
	contentType string
}

type readSeekNopCloser struct {
	*bytes.Reader
}

func (readSeekNopCloser) Close() error { return nil }

func (s *staticStore) Backend() string { return filestore.BackendLocal }

func (s *staticStore) Put(context.Context, string, io.Reader, filestore.PutOptions) error {
	return nil
}

func (s *staticStore) Open(context.Context, string) (filestore.ReadSeekCloser, filestore.ObjectInfo, error) {
	return readSeekNopCloser{bytes.NewReader(s.content)}, s.objectInfo(), nil
}

func (s *staticStore) Stat(context.Context, string) (filestore.ObjectInfo, error) {
	return s.objectInfo(), nil
}

func (s *staticStore) Delete(context.Context, string) error { return nil }

func (s *staticStore) Exists(context.Context, string) (bool, error) { return true, nil }

func (s *staticStore) Health(context.Context) (filestore.HealthStatus, error) {
	return filestore.HealthStatus{Available: true, Backend: filestore.BackendLocal}, nil
}

func (s *staticStore) objectInfo() filestore.ObjectInfo {
	return filestore.ObjectInfo{
		Name:        s.name,
		SizeBytes:   int64(len(s.content)),
		ModifiedAt:  time.Unix(1700000000, 0).UTC(),
		ContentType: s.contentType,
	}
}

func newStaticStoreRouter(store *staticStore) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewHandler(NewServiceWithStore(StoreOptions{Store: store}))
	router := gin.New()
	handler.RegisterRoutes(router.Group("/api/v1"))
	return router
}

// TestSafeContentType pins the allowlist decision itself, independently of the
// HTTP layer: the extension wins when known, the store-reported type only gets
// a vote when the extension is unknown, and nothing outside the allowlist is
// ever inline.
func TestSafeContentType(t *testing.T) {
	cases := []struct {
		name       string
		provided   string
		wantType   string
		wantInline bool
	}{
		{"clip.mp4", "", "video/mp4", true},
		{"clip.MP4", "text/html", "video/mp4", true},
		{"shot.jpg", "", "image/jpeg", true},
		{"shot.jpeg", "", "image/jpeg", true},
		{"shot.webp", "", "image/webp", true},
		{"shot.png", "", "image/png", true},
		{"logo.svg", "image/svg+xml", "application/octet-stream", false},
		{"notes.txt", "", "application/octet-stream", false},
		{"notes.txt", "text/html", "application/octet-stream", false},
		{"archive.mp4.exe", "", "application/octet-stream", false},
		{"noext", "", "application/octet-stream", false},
		{"noext", "text/html", "application/octet-stream", false},
		{"noext", "image/png; charset=binary", "image/png", true},
		{"noext", "  IMAGE/JPEG  ", "image/jpeg", true},
		{"noext", "image/gif", "application/octet-stream", false},
		{"noext", "; charset=utf-8", "application/octet-stream", false},
	}

	for _, tc := range cases {
		t.Run(tc.name+"|"+tc.provided, func(t *testing.T) {
			gotType, gotInline := SafeContentType(tc.name, tc.provided)
			if gotType != tc.wantType {
				t.Errorf("SafeContentType(%q, %q) type = %q, want %q", tc.name, tc.provided, gotType, tc.wantType)
			}
			if gotInline != tc.wantInline {
				t.Errorf("SafeContentType(%q, %q) inline = %v, want %v", tc.name, tc.provided, gotInline, tc.wantInline)
			}
		})
	}
}

// TestHandler_ContentTypeAllowlistForRemoteObjects covers the store-reported
// type path: a remote backend can hand back any Content-Type it likes, and the
// handler must neither trust it blindly nor echo it into a document response.
func TestHandler_ContentTypeAllowlistForRemoteObjects(t *testing.T) {
	cases := []struct {
		name        string
		filename    string
		contentType string
		wantType    string
		wantInline  bool
	}{
		{
			name:        "remote html is an attachment",
			filename:    "snapshot.bin",
			contentType: "text/html",
			wantType:    "application/octet-stream",
			wantInline:  false,
		},
		{
			name:        "remote html with parameters is an attachment",
			filename:    "snapshot.bin",
			contentType: "text/html; charset=utf-8",
			wantType:    "application/octet-stream",
			wantInline:  false,
		},
		{
			name:        "svg filename never renders",
			filename:    "diagram.svg",
			contentType: "image/svg+xml",
			wantType:    "application/octet-stream",
			wantInline:  false,
		},
		{
			name:        "parameterized png normalizes to inline",
			filename:    "snapshot.bin",
			contentType: "image/png; charset=binary",
			wantType:    "image/png",
			wantInline:  true,
		},
		{
			name:        "allowlisted remote type goes inline",
			filename:    "clip.unknown",
			contentType: "video/mp4",
			wantType:    "video/mp4",
			wantInline:  true,
		},
		{
			name:        "no type at all stays opaque",
			filename:    "clip.unknown",
			contentType: "",
			wantType:    "application/octet-stream",
			wantInline:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := newStaticStoreRouter(&staticStore{
				content:     []byte("payload-bytes"),
				name:        tc.filename,
				contentType: tc.contentType,
			})

			recorder := doRequest(
				router,
				http.MethodGet,
				"/api/v1/media/content/snapshots/cam-01/2026-01-01/evt-1.bin",
				nil,
			)
			if recorder.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d (%s)", recorder.Code, recorder.Body.String())
			}
			if got := recorder.Header().Get("Content-Type"); got != tc.wantType {
				t.Errorf("Content-Type = %q, want %q", got, tc.wantType)
			}
			if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}

			disposition := recorder.Header().Get("Content-Disposition")
			if tc.wantInline {
				if disposition != "" {
					t.Errorf("expected inline response without Content-Disposition, got %q", disposition)
				}
				return
			}

			mediaType, params, err := mime.ParseMediaType(disposition)
			if err != nil {
				t.Fatalf("parse Content-Disposition %q: %v", disposition, err)
			}
			if mediaType != "attachment" {
				t.Errorf("expected attachment disposition, got %q", mediaType)
			}
			if params["filename"] != tc.filename {
				t.Errorf("filename = %q, want %q", params["filename"], tc.filename)
			}
		})
	}
}
