package mediafile

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// stubErrorStore is a filestore.Store whose every operation fails with err, so
// the HTTP layer can be exercised against the exact error shapes the real
// drivers produce without standing up a disk or an object server.
type stubErrorStore struct {
	err error
}

func (s stubErrorStore) Backend() string { return filestore.BackendLocal }

func (s stubErrorStore) Put(context.Context, string, io.Reader, filestore.PutOptions) error {
	return s.err
}

func (s stubErrorStore) Open(context.Context, string) (filestore.ReadSeekCloser, filestore.ObjectInfo, error) {
	return nil, filestore.ObjectInfo{}, s.err
}

func (s stubErrorStore) Stat(context.Context, string) (filestore.ObjectInfo, error) {
	return filestore.ObjectInfo{}, s.err
}

func (s stubErrorStore) Delete(context.Context, string) error { return s.err }

func (s stubErrorStore) Exists(context.Context, string) (bool, error) { return false, s.err }

func (s stubErrorStore) Health(context.Context) (filestore.HealthStatus, error) {
	return filestore.HealthStatus{}, s.err
}

func newErrorStoreRouter(err error) *gin.Engine {
	gin.SetMode(gin.TestMode)
	handler := NewHandler(NewServiceWithStore(StoreOptions{Store: stubErrorStore{err: err}}))
	router := gin.New()
	handler.RegisterRoutes(router.Group("/api/v1"))
	return router
}

type errorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func decodeErrorEnvelope(t *testing.T, body []byte) errorEnvelope {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, string(body))
	}
	if envelope.Code == "" || envelope.Code == "OK" {
		t.Fatalf("expected a failure code, got %q", envelope.Code)
	}
	return envelope
}

// TestHandlerStoreErrorsMapToStatus covers the status contract for every
// failure the store can hand up: an unusable media root is retryable (503)
// while an unreadable entry is a server fault (500). HEAD must report the same
// status as GET even though the body is suppressed.
func TestHandlerStoreErrorsMapToStatus(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "empty store",
			err:        apperr.Unavailable("MEDIA_ROOT_UNAVAILABLE", "Media store is not configured", filestore.ErrStoreUnavailable),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "MEDIA_ROOT_UNAVAILABLE",
		},
		{
			name:       "local root device changed",
			err:        apperr.Unavailable("MEDIA_ROOT_UNAVAILABLE", "Media root device changed", filestore.ErrStoreUnavailable),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "MEDIA_ROOT_UNAVAILABLE",
		},
		{
			name:       "s3 request canceled",
			err:        apperr.Unavailable("MEDIA_ROOT_UNAVAILABLE", "S3 storage request timed out or canceled", context.Canceled),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "MEDIA_ROOT_UNAVAILABLE",
		},
		{
			name:       "unknown read failure",
			err:        apperr.Internal("MEDIA_ENTRY_UNREADABLE", "Media entry could not be read", io.ErrUnexpectedEOF),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "MEDIA_ENTRY_UNREADABLE",
		},
	}

	endpoints := []struct {
		name   string
		method string
		target string
	}{
		{
			name:   "entry metadata",
			method: http.MethodGet,
			target: "/api/v1/media/entries/snapshots/cam-01/2026-01-01/evt-1.jpg",
		},
		{
			name:   "content stream",
			method: http.MethodGet,
			target: "/api/v1/media/content/recordings/cam-01/2026-01-01/10-00-00.mp4",
		},
		{
			name:   "content head probe",
			method: http.MethodHead,
			target: "/api/v1/media/content/recordings/cam-01/2026-01-01/10-00-00.mp4",
		},
	}

	for _, tc := range cases {
		for _, endpoint := range endpoints {
			t.Run(tc.name+"/"+endpoint.name, func(t *testing.T) {
				router := newErrorStoreRouter(tc.err)

				recorder := doRequest(router, endpoint.method, endpoint.target, nil)
				if recorder.Code != tc.wantStatus {
					t.Fatalf(
						"expected %d, got %d (%s)",
						tc.wantStatus,
						recorder.Code,
						recorder.Body.String(),
					)
				}

				// HEAD carries no body; the status is the contract there.
				if endpoint.method == http.MethodHead {
					return
				}

				envelope := decodeErrorEnvelope(t, recorder.Body.Bytes())
				if envelope.Code != tc.wantCode {
					t.Fatalf("expected code %q, got %q", tc.wantCode, envelope.Code)
				}
			})
		}
	}
}

// TestHandlerStoreErrorsAreLocalized proves the code-to-message mapping is
// resolved per request rather than echoing the Go-side message.
func TestHandlerStoreErrorsAreLocalized(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		messages   map[string]string
	}{
		{
			name:       "root unavailable",
			err:        apperr.Unavailable("MEDIA_ROOT_UNAVAILABLE", "S3 storage request timed out or canceled", context.Canceled),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "MEDIA_ROOT_UNAVAILABLE",
			messages: map[string]string{
				"en":      "Media root is unavailable",
				"zh-Hans": "媒体根目录不可用",
				"zh-Hant": "媒體根目錄無法使用",
			},
		},
		{
			name:       "entry unreadable",
			err:        apperr.Internal("MEDIA_ENTRY_UNREADABLE", "Media entry could not be read", io.ErrUnexpectedEOF),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "MEDIA_ENTRY_UNREADABLE",
			messages: map[string]string{
				"en":      "Media entry could not be read",
				"zh-Hans": "媒体文件无法读取",
				"zh-Hant": "媒體檔案無法讀取",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := newErrorStoreRouter(tc.err)

			for locale, want := range tc.messages {
				recorder := doRequest(
					router,
					http.MethodGet,
					"/api/v1/media/entries/snapshots/cam-01/2026-01-01/evt-1.jpg",
					map[string]string{"Accept-Language": locale},
				)
				if recorder.Code != tc.wantStatus {
					t.Fatalf("%s: expected %d, got %d", locale, tc.wantStatus, recorder.Code)
				}
				envelope := decodeErrorEnvelope(t, recorder.Body.Bytes())
				if envelope.Code != tc.wantCode {
					t.Fatalf("%s: expected code %q, got %q", locale, tc.wantCode, envelope.Code)
				}
				if envelope.Message != want {
					t.Errorf("%s: message = %q, want %q", locale, envelope.Message, want)
				}
			}
		})
	}
}

// TestHandlerRootsStoreFailureIsNotSilent records that a failing store reports
// available=false instead of claiming a healthy empty root.
func TestHandlerRootsStoreFailureIsNotSilent(t *testing.T) {
	router := newErrorStoreRouter(apperr.Unavailable(
		"MEDIA_ROOT_UNAVAILABLE",
		"Media store is unavailable",
		filestore.ErrStoreUnavailable,
	))

	recorder := doRequest(router, http.MethodGet, "/api/v1/media/roots", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200 with available=false, got %d (%s)", recorder.Code, recorder.Body.String())
	}

	var envelope struct {
		Code string           `json:"code"`
		Data *MediaRootStatus `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if envelope.Data == nil {
		t.Fatal("expected root info")
	}
	if envelope.Data.Available {
		t.Fatal("expected Available=false when the store health check fails")
	}
}
