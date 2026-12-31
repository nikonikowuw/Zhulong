package app

// Person, gallery, and face feature extractor adapters.

import (
	"context"
	"errors"
	"fmt"

	"github.com/nikonikowuw/Zhulong/internal/algo/faceextract"
	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/modules/person"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
)

type personGalleryAdapter struct {
	broadcaster *algorunner.GalleryBroadcaster
}

func (a *personGalleryAdapter) BroadcastUpsert(ctx context.Context, item person.GalleryItem) error {
	if a.broadcaster == nil {
		return nil
	}
	return a.broadcaster.BroadcastUpsert(ctx, algorunner.GalleryUpsertPayload{
		FaceID:     item.FaceID,
		PersonID:   item.PersonID,
		PersonName: item.PersonName,
		ImagePath:  item.ImagePath,
		Features:   item.Features,
	})
}

func (a *personGalleryAdapter) BroadcastDelete(ctx context.Context, faceID, personID string) error {
	if a.broadcaster == nil {
		return nil
	}
	return a.broadcaster.BroadcastDelete(ctx, faceID, personID)
}

// personKeyBackfillerAdapter bridges the person domain's first-time business-key binding
// onto recognitions already captured for that person.
//
// The translation lives here rather than in either domain: person owns the binding, the
// record store owns the recognitions table, and neither may reach into the other.
type personKeyBackfillerAdapter struct {
	store *record.Store
}

func (a *personKeyBackfillerAdapter) BackfillPersonExternalID(
	ctx context.Context,
	personRowID, externalID string,
) (int64, error) {
	if a.store == nil {
		return 0, nil
	}
	return a.store.BackfillPersonExternalID(ctx, personRowID, externalID)
}

type supervisorGallerySyncAdapter struct {
	service *person.Service
}

func (a *supervisorGallerySyncAdapter) GetGallerySyncData(
	ctx context.Context,
) ([]algorunner.GallerySyncItem, error) {
	if a.service == nil {
		return nil, nil
	}
	items, err := a.service.GetGallerySyncData(ctx)
	if err != nil {
		return nil, err
	}
	algoItems := make([]algorunner.GallerySyncItem, len(items))
	for i, item := range items {
		algoItems[i] = algorunner.GallerySyncItem{
			FaceID:     item.FaceID,
			PersonID:   item.PersonID,
			PersonName: item.PersonName,
			ImagePath:  item.ImagePath,
			Features:   item.Features,
		}
	}
	return algoItems, nil
}

// faceFeatureExtractorAdapter bridges internal/algo/faceextract to person.FaceFeatureExtractor.
//
// The translation lives here rather than in internal/modules/person so the domain package
// keeps its "no dependency on process/pipe/codec" boundary. The mapping rules:
//
//   - an undecodable upload, or one the size guard rejects → person.ErrUnsupportedImageFormat
//     (the caller's input is unusable; answering 500 would blame the server);
//   - "no face in the photo" → person.ErrNoFaceDetected;
//   - "more than one face in the photo" → person.ErrMultipleFaces (a group shot must
//     be rejected instead of enrolling whichever face scored highest);
//   - anything else (crash, timeout, protocol desync, package missing) → the raw error,
//     which the service reports as a server failure.
//
// It never fabricates a vector: a zero embedding is indistinguishable from a real
// enrollment in storage and would silently never match.
// defaultFaceDecodeConcurrency caps simultaneous host-side image decodes so
// concurrent 4096x4096 uploads cannot exhaust memory before entering the
// single-file faceextract client queue.
const defaultFaceDecodeConcurrency = 2

type faceFeatureExtractorAdapter struct {
	client    *faceextract.Client
	decodeSem chan struct{}
}

func newFaceFeatureExtractorAdapter(client *faceextract.Client) *faceFeatureExtractorAdapter {
	return &faceFeatureExtractorAdapter{
		client:    client,
		decodeSem: make(chan struct{}, defaultFaceDecodeConcurrency),
	}
}

func (a *faceFeatureExtractorAdapter) Close() error {
	if a == nil || a.client == nil {
		return nil
	}
	return a.client.Close()
}

func (a *faceFeatureExtractorAdapter) ExtractFaceFeature(
	ctx context.Context,
	imageBytes []byte,
) ([]float32, error) {
	if len(imageBytes) == 0 {
		return nil, fmt.Errorf("%w: empty image", person.ErrUnsupportedImageFormat)
	}
	if a.decodeSem != nil {
		select {
		case a.decodeSem <- struct{}{}:
			defer func() { <-a.decodeSem }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	pixels, width, height, err := faceextract.DecodeToRGB24(imageBytes)
	if err != nil {
		// Decoding happens on the host: the package skeleton links no codec.
		return nil, fmt.Errorf("%w: %v", person.ErrUnsupportedImageFormat, err)
	}

	features, err := a.client.Extract(ctx, faceextract.Frame{
		Width:  uint32(width),
		Height: uint32(height),
		Format: faceextract.FormatRGB24,
		Pixels: pixels,
	})
	if err != nil {
		switch {
		case errors.Is(err, faceextract.ErrNoFaceDetected):
			return nil, fmt.Errorf("%w: %v", person.ErrNoFaceDetected, err)
		case errors.Is(err, faceextract.ErrInvalidArgument):
			return nil, fmt.Errorf("%w: %v", person.ErrUnsupportedImageFormat, err)
		case errors.Is(err, faceextract.ErrAmbiguous):
			return nil, fmt.Errorf("%w: %v", person.ErrMultipleFaces, err)
		}
		return nil, err
	}
	return features, nil
}
