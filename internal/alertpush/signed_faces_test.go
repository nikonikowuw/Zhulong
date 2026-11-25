package alertpush

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/apperr"
	"github.com/nikonikowuw/Zhulong/internal/filestore"
	"github.com/nikonikowuw/Zhulong/internal/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/record"
)

// fakeFaceReader serves enrolled photos from memory and records lookups.
type fakeFaceReader struct {
	mu      sync.Mutex
	images  map[string][]byte
	lookups []string
}

func (f *fakeFaceReader) OpenFaceImageByFaceID(
	_ context.Context,
	faceID string,
) (filestore.ReadSeekCloser, filestore.ObjectInfo, error) {
	f.mu.Lock()
	f.lookups = append(f.lookups, faceID)
	data, ok := f.images[faceID]
	f.mu.Unlock()

	if !ok {
		return nil, filestore.ObjectInfo{}, apperr.NotFound("FACE_NOT_FOUND", "Face not found", nil)
	}
	return faceReadSeekCloser{bytes.NewReader(data)}, filestore.ObjectInfo{
		Name:        faceID + ".jpg",
		SizeBytes:   int64(len(data)),
		ModifiedAt:  time.Unix(1700000000, 0).UTC(),
		ContentType: "image/jpeg",
	}, nil
}

func (f *fakeFaceReader) recordedLookups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.lookups))
	copy(out, f.lookups)
	return out
}

// faceReadSeekCloser adapts an in-memory photo to the reader the handler needs.
type faceReadSeekCloser struct {
	*bytes.Reader
}

func (faceReadSeekCloser) Close() error { return nil }

type signedMediaFixture struct {
	router    *gin.Engine
	signer    *URLSigner
	faces     *fakeFaceReader
	mediaRoot string
	driver    *filestore.LocalDriver
}

func newSignedMediaFixture(t *testing.T) *signedMediaFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	signer, err := loadOrCreateSigningKey(t.TempDir())
	if err != nil {
		t.Fatalf("loadOrCreateSigningKey: %v", err)
	}

	root := t.TempDir()
	snapshot := filepath.Join(root, "snapshots", "cam-01", "2026-11-03", "evt-1.jpg")
	if err := os.MkdirAll(filepath.Dir(snapshot), 0o755); err != nil {
		t.Fatalf("create snapshot dir: %v", err)
	}
	if err := os.WriteFile(snapshot, []byte("snapshot-bytes"), 0o644); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}

	driver := filestore.NewLocalDriver(filestore.LocalConfig{RootDir: root})
	t.Cleanup(func() {
		if err := driver.Close(); err != nil {
			t.Errorf("close driver: %v", err)
		}
	})

	faces := &fakeFaceReader{images: map[string][]byte{
		"01J8ZFACE0000000000000000": []byte("face-bytes"),
	}}

	handler := NewSignedMediaHandler(
		signer,
		mediafile.NewHandler(mediafile.NewServiceWithStore(mediafile.StoreOptions{Store: driver})),
		faces,
		zap.NewNop(),
	)
	router := gin.New()
	handler.RegisterRoutes(router.Group("/api/v1"))

	return &signedMediaFixture{router: router, signer: signer, faces: faces, mediaRoot: root, driver: driver}
}

// signedURL mints a real signed URL and returns it host-less, which is what the
// httptest router can serve.
func (f *signedMediaFixture) signedURL(t *testing.T, relPath string, ttl time.Duration) string {
	t.Helper()
	signed, err := generateSignedURL("https://nvr.example", f.signer, relPath, ttl)
	if err != nil {
		t.Fatalf("generateSignedURL(%q): %v", relPath, err)
	}
	parsed, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed url %q: %v", signed, err)
	}
	return parsed.Path + "?" + parsed.RawQuery
}

func (f *signedMediaFixture) do(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, req)
	return recorder
}

func decodeAlertEnvelope(t *testing.T, recorder *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var envelope struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, recorder.Body.String())
	}
	return envelope.Code, envelope.Message
}

// TestSignedMediaFaces covers the faces branch of /media/signed: a valid
// signature streams the photo, and every path shape the signature must not admit
// fails closed with 403 rather than reaching the reader.
func TestSignedMediaFaces(t *testing.T) {
	fixture := newSignedMediaFixture(t)
	const faceID = "01J8ZFACE0000000000000000"

	t.Run("valid signature streams the photo", func(t *testing.T) {
		recorder := fixture.do(t, fixture.signedURL(t, "faces/"+faceID, time.Hour))
		if recorder.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", recorder.Code, recorder.Body.String())
		}
		if got := recorder.Body.String(); got != "face-bytes" {
			t.Fatalf("body = %q", got)
		}
		if got := recorder.Header().Get("Content-Type"); got != "image/jpeg" {
			t.Errorf("Content-Type = %q, want image/jpeg", got)
		}
		if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := recorder.Header().Get("Content-Disposition"); got != "" {
			t.Errorf("expected inline response, got Content-Disposition %q", got)
		}

		lookups := fixture.faces.recordedLookups()
		if len(lookups) == 0 || lookups[len(lookups)-1] != faceID {
			t.Fatalf("expected a lookup for %q, got %v", faceID, lookups)
		}
	})

	t.Run("unknown face is 404", func(t *testing.T) {
		recorder := fixture.do(t, fixture.signedURL(t, "faces/01J8ZMISSING000000000000", time.Hour))
		if recorder.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d (%s)", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("expired signature is 403", func(t *testing.T) {
		recorder := fixture.do(t, fixture.signedURL(t, "faces/"+faceID, -time.Minute))
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%s)", recorder.Code, recorder.Body.String())
		}
		if code, _ := decodeAlertEnvelope(t, recorder); code != CodeMediaURLExpired {
			t.Fatalf("expected %s, got %q", CodeMediaURLExpired, code)
		}
	})

	t.Run("tampered signature is 403", func(t *testing.T) {
		signed := fixture.signedURL(t, "faces/"+faceID, time.Hour)
		parsed, err := url.Parse(signed)
		if err != nil {
			t.Fatalf("parse signed url: %v", err)
		}
		query := parsed.Query()
		query.Set("sig", query.Get("sig")+"x")
		parsed.RawQuery = query.Encode()

		recorder := fixture.do(t, parsed.String())
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%s)", recorder.Code, recorder.Body.String())
		}
		if code, _ := decodeAlertEnvelope(t, recorder); code != CodeMediaURLInvalid {
			t.Fatalf("expected %s, got %q", CodeMediaURLInvalid, code)
		}
	})

	// Every one of these shapes is unsignable, so a URL carrying them can only
	// be hand-built; the point is that the verifier refuses before any read.
	disallowed := []string{
		"faces/../snapshots/cam-01/2026-11-03/evt-1.jpg",
		"faces/a/b",
		"faces/",
		"faces/.%2e/x",
	}
	for _, relPath := range disallowed {
		t.Run("rejected "+relPath, func(t *testing.T) {
			if _, err := fixture.signer.Sign(relPath, time.Now().Add(time.Hour).Unix()); err == nil {
				t.Fatalf("expected %q to be unsignable", relPath)
			}

			target := "/api/v1/media/signed/" + relPath +
				"?exp=" + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) +
				"&sig=Zm9yZ2Vk"
			recorder := fixture.do(t, target)
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for %q, got %d (%s)", relPath, recorder.Code, recorder.Body.String())
			}
		})
	}
}

// TestSignedMediaSnapshotsUnchanged proves the faces branch did not widen or
// alter snapshot delivery.
func TestSignedMediaSnapshotsUnchanged(t *testing.T) {
	fixture := newSignedMediaFixture(t)

	recorder := fixture.do(t, fixture.signedURL(t, "snapshots/cam-01/2026-11-03/evt-1.jpg", time.Hour))
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Body.String(); got != "snapshot-bytes" {
		t.Fatalf("body = %q", got)
	}
	if got := recorder.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("Content-Type = %q, want image/jpeg", got)
	}

	// recordings/ and exports/ must not become reachable through this route.
	for _, relPath := range []string{"recordings/cam-01/a.mp4", "exports/task-1.mp4"} {
		if _, err := fixture.signer.Sign(relPath, time.Now().Add(time.Hour).Unix()); err == nil {
			t.Fatalf("expected %q to remain unsignable", relPath)
		}
	}
}

// TestSignedMediaRateLimitKeepsBurstContract pins the limiter that was already in
// place: a burst is allowed, sustained hammering is throttled.
func TestSignedMediaRateLimitKeepsBurstContract(t *testing.T) {
	fixture := newSignedMediaFixture(t)
	const faceID = "01J8ZFACE0000000000000000"
	target := fixture.signedURL(t, "faces/"+faceID, time.Hour)

	sawTooMany := false
	for i := 0; i < 200; i++ {
		recorder := fixture.do(t, target)
		if recorder.Code == http.StatusTooManyRequests {
			sawTooMany = true
			break
		}
	}
	if !sawTooMany {
		t.Fatal("expected sustained requests to be rate limited with 429")
	}
}

// TestResolveImageURLsSignsFacesPath covers the dispatcher payload: the reference
// image must be addressable (faces/<id>), sized only when the bytes were read
// locally, and the payload must not carry the internal face key.
func TestResolveImageURLsSignsFacesPath(t *testing.T) {
	signer, err := loadOrCreateSigningKey(t.TempDir())
	if err != nil {
		t.Fatalf("loadOrCreateSigningKey: %v", err)
	}
	const faceID = "01J8ZFACE0000000000000000"

	event := record.AlarmEvent{
		EventType: record.EventTypeFaceRecognition,
		Face: &record.FaceEventData{
			Matched:          true,
			GalleryImagePath: "faces/legacy-name.jpg",
			FaceID:           faceID,
		},
	}

	images := resolveImageURLs(context.Background(), imageURLParams{
		PublicBaseURL: "https://nvr.example",
		Signer:        signer,
		TTL:           time.Hour,
	}, event)

	if len(images) != 1 {
		t.Fatalf("expected 1 image, got %d: %+v", len(images), images)
	}
	ref := images[0]
	if ref.Role != ImageRoleReference {
		t.Fatalf("expected reference role, got %q", ref.Role)
	}
	if ref.URL == nil || *ref.URL == "" {
		t.Fatal("expected a signed URL for the reference image")
	}
	parsed, err := url.Parse(*ref.URL)
	if err != nil {
		t.Fatalf("parse signed url: %v", err)
	}
	if got := parsed.Path; got != "/api/v1/media/signed/faces/"+faceID {
		t.Fatalf("signed path = %q", got)
	}
	if ref.SizeBytes != nil {
		t.Errorf("expected no size for a face image, got %d", *ref.SizeBytes)
	}
	if ref.MIME != imageMIMEJPEG {
		t.Errorf("MIME = %q, want %q", ref.MIME, imageMIMEJPEG)
	}
}

// TestImageCandidatesFallsBackToGalleryPath keeps events whose face key is gone
// on the stored gallery path instead of dropping the reference image.
func TestImageCandidatesFallsBackToGalleryPath(t *testing.T) {
	event := record.AlarmEvent{
		EventType: record.EventTypeFaceRecognition,
		Face: &record.FaceEventData{
			GalleryImagePath: "snapshots/cam-01/2026-11-03/gallery.jpg",
		},
	}

	candidates := imageCandidates(event)
	if len(candidates) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(candidates))
	}
	if got := candidateSigningPath(candidates[0]); got != "snapshots/cam-01/2026-11-03/gallery.jpg" {
		t.Fatalf("signing path = %q", got)
	}
}
