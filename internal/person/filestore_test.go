package person

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/apperr"
	"github.com/nikonikowuw/Zhulong/internal/database"
	"github.com/nikonikowuw/Zhulong/internal/filestore"
	"go.uber.org/zap"
)

func newMemoryStoreService(t *testing.T, store filestore.Store) *Service {
	t.Helper()
	ctx := context.Background()

	dbStore := database.New(t.TempDir(), zap.NewNop())
	if err := dbStore.OpenAndMigrate(ctx); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	t.Cleanup(func() {
		if err := dbStore.Close(); err != nil {
			t.Logf("close test db: %v", err)
		}
	})

	return NewService(
		NewStore(dbStore),
		t.TempDir(),
		zap.NewNop(),
		Options{Extractor: defaultTestExtractor(), FileStore: store},
	)
}

// TestOpenFaceImageByFaceID covers the dispatcher-facing read: it knows the face
// key from a stored recognition event and must not need the person id, but a
// missing row, a missing object and an unusable store still have to stay
// distinguishable so the signed-media route can answer 404 vs 503/500.
func TestOpenFaceImageByFaceID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	memStore := filestore.NewMemoryDriver()
	svc := newMemoryStoreService(t, memStore)

	owner, err := svc.CreatePerson(ctx, CreatePersonRequest{Name: "Owner"})
	if err != nil {
		t.Fatalf("CreatePerson: %v", err)
	}
	face, err := svc.AddFaceWithReader(ctx, owner.ID, "photo.png", bytes.NewReader(testPNGBytes))
	if err != nil {
		t.Fatalf("AddFaceWithReader: %v", err)
	}

	t.Run("existing face", func(t *testing.T) {
		rc, info, err := svc.OpenFaceImageByFaceID(ctx, face.ID)
		if err != nil {
			t.Fatalf("OpenFaceImageByFaceID: %v", err)
		}
		defer rc.Close()

		data, readErr := io.ReadAll(rc)
		if readErr != nil {
			t.Fatalf("read face bytes: %v", readErr)
		}
		if !bytes.Equal(data, testPNGBytes) {
			t.Fatalf("face bytes mismatch: got %d bytes", len(data))
		}
		if info.SizeBytes != int64(len(testPNGBytes)) {
			t.Fatalf("size = %d, want %d", info.SizeBytes, len(testPNGBytes))
		}
	})

	t.Run("unknown face id", func(t *testing.T) {
		_, _, err := svc.OpenFaceImageByFaceID(ctx, "face_missing")
		requireDomainError(t, err, apperr.KindNotFound, "FACE_NOT_FOUND")
	})

	t.Run("blank face id", func(t *testing.T) {
		_, _, err := svc.OpenFaceImageByFaceID(ctx, "   ")
		requireDomainError(t, err, apperr.KindNotFound, "FACE_NOT_FOUND")
	})

	t.Run("row exists but object is gone", func(t *testing.T) {
		if err := memStore.Delete(ctx, "faces/"+face.ImagePath); err != nil {
			t.Fatalf("delete face object: %v", err)
		}
		_, _, err := svc.OpenFaceImageByFaceID(ctx, face.ID)
		requireDomainError(t, err, apperr.KindNotFound, "IMAGE_NOT_FOUND")
	})

	t.Run("store unavailable", func(t *testing.T) {
		// Re-enroll so the row points at an object again, then take the store down.
		replaced, err := svc.AddFaceWithReader(ctx, owner.ID, "photo.png", bytes.NewReader(testPNGBytes))
		if err != nil {
			t.Fatalf("re-enroll: %v", err)
		}
		memStore.SetUnavailable(true)
		t.Cleanup(func() { memStore.SetUnavailable(false) })

		_, _, err = svc.OpenFaceImageByFaceID(ctx, replaced.ID)
		if err == nil {
			t.Fatal("expected an error when the store is unavailable")
		}
		var appErr *apperr.Error
		if !errors.As(err, &appErr) {
			t.Fatalf("expected *apperr.Error, got %T: %v", err, err)
		}
		if appErr.Code != "STORAGE_ERROR" {
			t.Fatalf("expected STORAGE_ERROR, got %q", appErr.Code)
		}
	})
}

func TestPersonService_PluggableFileStoreAndLegacyKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbDir := t.TempDir()

	dbStore := database.New(dbDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(ctx); err != nil {
		t.Fatalf("OpenAndMigrate: %v", err)
	}
	t.Cleanup(func() {
		if err := dbStore.Close(); err != nil {
			t.Logf("close test db: %v", err)
		}
	})

	memStore := filestore.NewMemoryDriver()
	svc := NewService(
		NewStore(dbStore),
		t.TempDir(),
		zap.NewNop(),
		Options{
			Extractor: defaultTestExtractor(),
			FileStore: memStore,
		},
	)

	p, err := svc.CreatePerson(ctx, CreatePersonRequest{Name: "RemoteUser"})
	if err != nil {
		t.Fatalf("CreatePerson: %v", err)
	}

	face, err := svc.AddFaceWithReader(
		ctx,
		p.ID,
		"photo.png",
		bytes.NewReader(testPNGBytes),
	)
	if err != nil {
		t.Fatalf("AddFaceWithReader: %v", err)
	}

	// Stored under faces/<filename> in filestore while keeping plain filename in DB.
	remoteKey := "faces/" + face.ImagePath
	if ok, exErr := memStore.Exists(ctx, remoteKey); exErr != nil || !ok {
		t.Fatalf(
			"expected object %q in filestore, got ok=%v err=%v",
			remoteKey,
			ok,
			exErr,
		)
	}

	rc, info, err := svc.OpenFaceImage(ctx, p.ID, face.ID)
	if err != nil {
		t.Fatalf("OpenFaceImage: %v", err)
	}
	readBack, readErr := io.ReadAll(rc)
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("close reader: %v", closeErr)
	}
	if readErr != nil || !bytes.Equal(readBack, testPNGBytes) || info.SizeBytes != int64(len(testPNGBytes)) {
		t.Fatalf(
			"unexpected image content/info: len=%d info=%+v err=%v",
			len(readBack),
			info,
			readErr,
		)
	}

	// Re-extraction reads stored image cleanly via filestore.
	reextracted, procErr := svc.readStoredFaceImage(face.ImagePath)
	if procErr != nil {
		t.Fatalf("readStoredFaceImage failed: %+v", procErr)
	}
	if !bytes.Equal(reextracted, testPNGBytes) {
		t.Fatalf("reextracted bytes mismatch")
	}

	// Legacy plain filename already present in filestore under faces/ resolves cleanly.
	putErr := memStore.Put(
		ctx,
		"faces/legacy_plain.jpg",
		bytes.NewReader(testPNGBytes),
		filestore.PutOptions{Size: int64(len(testPNGBytes))},
	)
	if putErr != nil {
		t.Fatalf("seed legacy object: %v", putErr)
	}
	legacyBytes, procErr := svc.readStoredFaceImage("legacy_plain.jpg")
	if procErr != nil || !bytes.Equal(legacyBytes, testPNGBytes) {
		t.Fatalf("expected legacy plain key resolution, err=%+v", procErr)
	}

	// Removing face removes object from filestore as well.
	if err := svc.DeleteFace(ctx, p.ID, face.ID); err != nil {
		t.Fatalf("DeleteFace: %v", err)
	}
	if exists, existsErr := memStore.Exists(ctx, remoteKey); existsErr != nil || exists {
		t.Fatalf(
			"expected object %q deleted after DeleteFace, exists=%v err=%v",
			remoteKey,
			exists,
			existsErr,
		)
	}
}
