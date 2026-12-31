package record

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"
)

type fakeRetentionPolicy struct {
	calls []string

	enqueueErr  error
	directErr   error
	pruneErr    error
	pendingErr  error
	enqueueN    int64
	directN     int64
	pruneResult PruneResult
	pendingN    int64

	enqueuedIDs []string
	deletedIDs  []string
	pendingLim  []int
}

func (f *fakeRetentionPolicy) EnqueueSnapshotDeletes(_ context.Context, ids []string) (int64, error) {
	f.calls = append(f.calls, "enqueue")
	f.enqueuedIDs = append([]string(nil), ids...)
	return f.enqueueN, f.enqueueErr
}

func (f *fakeRetentionPolicy) DeleteBySnapshotIDs(_ context.Context, ids []string) (int64, error) {
	f.calls = append(f.calls, "direct")
	f.deletedIDs = append([]string(nil), ids...)
	return f.directN, f.directErr
}

func (f *fakeRetentionPolicy) PruneNow(context.Context) (PruneResult, error) {
	f.calls = append(f.calls, "prune")
	return f.pruneResult, f.pruneErr
}

func (f *fakeRetentionPolicy) ProcessPendingSnapshotDeletes(_ context.Context, limit int) (int64, error) {
	f.calls = append(f.calls, "pending")
	f.pendingLim = append(f.pendingLim, limit)
	return f.pendingN, f.pendingErr
}

type fakeAlarmEvidenceStore struct {
	calls []string

	enqueueAlarmErr error
	enqueueClipErr  error
	processAlarmErr error
	processClipErr  error
	deleteErr       error
	deleteN         int64
	existing        map[string]bool
	existErr        error

	enqueuedAlarmIDs []string
	enqueuedClipIDs  []string
	deleteIDs        []string
	existingID       []string
}

func (f *fakeAlarmEvidenceStore) EnqueueAlarmDeletes(_ context.Context, ids []string) (int64, error) {
	f.calls = append(f.calls, "enqueue_alarm")
	if f.enqueueAlarmErr != nil {
		return 0, f.enqueueAlarmErr
	}
	f.enqueuedAlarmIDs = append([]string(nil), ids...)
	return int64(len(ids)), nil
}

func (f *fakeAlarmEvidenceStore) EnqueueClipDeletes(_ context.Context, ids []string) (int64, error) {
	f.calls = append(f.calls, "enqueue_clip")
	if f.enqueueClipErr != nil {
		return 0, f.enqueueClipErr
	}
	f.enqueuedClipIDs = append([]string(nil), ids...)
	return int64(len(ids)), nil
}

func (f *fakeAlarmEvidenceStore) ProcessPendingAlarmDeletes(context.Context, int) (int64, error) {
	f.calls = append(f.calls, "drain_alarm")
	if f.processAlarmErr != nil {
		return 0, f.processAlarmErr
	}
	if len(f.enqueuedAlarmIDs) > 0 {
		f.deleteIDs = append(f.deleteIDs, f.enqueuedAlarmIDs...)
		f.enqueuedAlarmIDs = nil
		return f.deleteN, nil
	}
	return 0, nil
}

func (f *fakeAlarmEvidenceStore) ProcessPendingClipDeletes(
	ctx context.Context,
	_ int,
	reconcile func(context.Context, []string) error,
) (int64, error) {
	f.calls = append(f.calls, "drain_clip")
	if f.processClipErr != nil {
		return 0, f.processClipErr
	}
	if len(f.enqueuedClipIDs) == 0 || reconcile == nil {
		return 0, nil
	}
	ids := append([]string(nil), f.enqueuedClipIDs...)
	if err := reconcile(ctx, ids); err != nil {
		return 0, err
	}
	f.enqueuedClipIDs = nil
	return int64(len(ids)), nil
}

func (f *fakeAlarmEvidenceStore) DeleteAlarmsByIDs(_ context.Context, ids []string) (int64, error) {
	f.calls = append(f.calls, "direct_alarm")
	f.deleteIDs = append([]string(nil), ids...)
	return f.deleteN, f.deleteErr
}

func (f *fakeAlarmEvidenceStore) ExistingAlarmIDs(_ context.Context, ids []string) (map[string]bool, error) {
	f.existingID = append([]string(nil), ids...)
	return f.existing, f.existErr
}

func newTestBridge(p RetentionPolicy, s AlarmEvidenceStore, reconcile func(context.Context, []string) error) *StorageRetentionBridge {
	return NewStorageRetentionBridge(p, s, zap.NewNop(), reconcile)
}

func TestStorageRetentionBridgeAfterPrune(t *testing.T) {
	policy := &fakeRetentionPolicy{
		enqueueN:    2,
		pruneResult: PruneResult{Recognitions: 1, Captures: 3},
		pendingN:    1,
	}
	bridge := newTestBridge(policy, &fakeAlarmEvidenceStore{}, nil)

	bridge.AfterPrune(context.Background(), []string{"snap-1", "snap-2"})

	wantCalls := []string{"enqueue", "pending", "prune"}
	if len(policy.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if policy.calls[i] != want {
			t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
		}
	}
	if len(policy.enqueuedIDs) != 2 || policy.enqueuedIDs[0] != "snap-1" {
		t.Fatalf("enqueued IDs = %v", policy.enqueuedIDs)
	}
	if len(policy.pendingLim) != 1 || policy.pendingLim[0] != 0 {
		t.Fatalf("pending limits = %v, want [0]", policy.pendingLim)
	}
}

func TestStorageRetentionBridgeAfterPruneFallsBackToDirectDelete(t *testing.T) {
	policy := &fakeRetentionPolicy{
		enqueueErr: errors.New("db busy"),
		directN:    2,
	}
	bridge := newTestBridge(policy, &fakeAlarmEvidenceStore{}, nil)

	bridge.AfterPrune(context.Background(), []string{"snap-1", "snap-2"})

	wantCalls := []string{"enqueue", "direct", "pending", "prune"}
	if len(policy.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if policy.calls[i] != want {
			t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
		}
	}
	if len(policy.deletedIDs) != 2 || policy.deletedIDs[1] != "snap-2" {
		t.Fatalf("direct delete IDs = %v", policy.deletedIDs)
	}
}

func TestStorageRetentionBridgeAfterPruneDirectDeleteFailureStillRunsSafetyNet(t *testing.T) {
	policy := &fakeRetentionPolicy{
		enqueueErr: errors.New("db busy"),
		directErr:  errors.New("still busy"),
		pruneErr:   errors.New("prune failed"),
		pendingErr: errors.New("pending failed"),
	}
	bridge := newTestBridge(policy, &fakeAlarmEvidenceStore{}, nil)

	bridge.AfterPrune(context.Background(), []string{"snap-1"})

	wantCalls := []string{"enqueue", "direct", "pending", "prune"}
	if len(policy.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if policy.calls[i] != want {
			t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
		}
	}
}

func TestStorageRetentionBridgeAfterPruneEmptySkipsOutbox(t *testing.T) {
	policy := &fakeRetentionPolicy{}
	bridge := newTestBridge(policy, &fakeAlarmEvidenceStore{}, nil)

	bridge.AfterPrune(context.Background(), nil)

	wantCalls := []string{"pending", "prune"}
	if len(policy.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if policy.calls[i] != want {
			t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
		}
	}
}

func TestStorageRetentionBridgeAfterPrunePendingErrorDoesNotBlockTTL(t *testing.T) {
	policy := &fakeRetentionPolicy{pendingErr: errors.New("pending failed")}
	bridge := newTestBridge(policy, &fakeAlarmEvidenceStore{}, nil)

	bridge.AfterPrune(context.Background(), []string{"snap-1"})

	wantCalls := []string{"enqueue", "pending", "prune"}
	if len(policy.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if policy.calls[i] != want {
			t.Fatalf("calls = %v, want %v", policy.calls, wantCalls)
		}
	}
}

func TestStorageRetentionBridgeEmergencyPrune(t *testing.T) {
	store := &fakeAlarmEvidenceStore{deleteN: 1}
	var reconciled []string
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, func(_ context.Context, ids []string) error {
		reconciled = append(reconciled, ids...)
		return nil
	})

	bridge.AfterEmergencyAlarmPrune(context.Background(), []string{"alarm-1"}, []string{"clip-1", "clip-2"})

	wantCalls := []string{"enqueue_alarm", "enqueue_clip", "drain_alarm", "drain_clip"}
	if len(store.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", store.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if store.calls[i] != want {
			t.Fatalf("calls = %v, want %v", store.calls, wantCalls)
		}
	}
	if len(store.deleteIDs) != 1 || store.deleteIDs[0] != "alarm-1" {
		t.Fatalf("deleted alarm IDs = %v", store.deleteIDs)
	}
	if len(reconciled) != 2 || reconciled[0] != "clip-1" || reconciled[1] != "clip-2" {
		t.Fatalf("reconciled clip IDs = %v", reconciled)
	}
}

func TestStorageRetentionBridgeEmergencyPruneSkipsClipsWhenAlarmDeleteFails(t *testing.T) {
	store := &fakeAlarmEvidenceStore{processAlarmErr: errors.New("delete failed")}
	reconciled := false
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, func(context.Context, []string) error {
		reconciled = true
		return nil
	})

	bridge.AfterEmergencyAlarmPrune(context.Background(), []string{"alarm-1"}, []string{"clip-1"})

	if reconciled {
		t.Fatal("clip reconciliation must be skipped when alarm deletion failed")
	}
	if len(store.enqueuedClipIDs) != 1 || store.enqueuedClipIDs[0] != "clip-1" {
		t.Fatalf("clip ID must stay queued in outbox, got %v", store.enqueuedClipIDs)
	}
}

func TestStorageRetentionBridgeEmergencyPruneEnqueueFallback(t *testing.T) {
	store := &fakeAlarmEvidenceStore{enqueueAlarmErr: errors.New("db busy"), deleteN: 1}
	var reconciled []string
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, func(_ context.Context, ids []string) error {
		reconciled = append(reconciled, ids...)
		return nil
	})

	bridge.AfterEmergencyAlarmPrune(context.Background(), []string{"alarm-1"}, []string{"clip-1"})

	wantCalls := []string{"enqueue_alarm", "enqueue_clip", "direct_alarm", "drain_alarm", "drain_clip"}
	if len(store.calls) != len(wantCalls) {
		t.Fatalf("calls = %v, want %v", store.calls, wantCalls)
	}
	for i, want := range wantCalls {
		if store.calls[i] != want {
			t.Fatalf("calls = %v, want %v", store.calls, wantCalls)
		}
	}
	if len(reconciled) != 1 || reconciled[0] != "clip-1" {
		t.Fatalf("reconciled = %v, want [clip-1]", reconciled)
	}
}

func TestStorageRetentionBridgeAfterPruneDrainsPendingEmergencyDeletes(t *testing.T) {
	store := &fakeAlarmEvidenceStore{
		enqueuedAlarmIDs: []string{"alarm-stale"},
		enqueuedClipIDs:  []string{"clip-stale"},
		deleteN:          1,
	}
	var reconciled []string
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, func(_ context.Context, ids []string) error {
		reconciled = append(reconciled, ids...)
		return nil
	})

	bridge.AfterPrune(context.Background(), nil)

	if len(store.deleteIDs) != 1 || store.deleteIDs[0] != "alarm-stale" {
		t.Fatalf("deleted alarm IDs = %v, want [alarm-stale]", store.deleteIDs)
	}
	if len(reconciled) != 1 || reconciled[0] != "clip-stale" {
		t.Fatalf("reconciled clip IDs = %v, want [clip-stale]", reconciled)
	}
}

func TestStorageRetentionBridgeEmergencyPruneWithoutClips(t *testing.T) {
	store := &fakeAlarmEvidenceStore{deleteN: 1}
	reconciled := false
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, func(context.Context, []string) error {
		reconciled = true
		return nil
	})

	bridge.AfterEmergencyAlarmPrune(context.Background(), []string{"alarm-1"}, nil)

	if reconciled {
		t.Fatal("clip reconciliation must not run without clip IDs")
	}
	if len(store.deleteIDs) != 1 {
		t.Fatalf("deleted alarm IDs = %v", store.deleteIDs)
	}
}

func TestStorageRetentionBridgeEvidenceGuard(t *testing.T) {
	store := &fakeAlarmEvidenceStore{existing: map[string]bool{"alarm-1": true}}
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, nil)

	got, err := bridge.EvidenceGuard(context.Background(), []string{"alarm-1", "alarm-2"})
	if err != nil {
		t.Fatalf("EvidenceGuard() error = %v", err)
	}
	if !got["alarm-1"] || got["alarm-2"] {
		t.Fatalf("EvidenceGuard() = %v", got)
	}
	if len(store.existingID) != 2 {
		t.Fatalf("forwarded IDs = %v", store.existingID)
	}
}

func TestStorageRetentionBridgeEvidenceGuardPropagatesError(t *testing.T) {
	wantErr := errors.New("query failed")
	store := &fakeAlarmEvidenceStore{existErr: wantErr}
	bridge := newTestBridge(&fakeRetentionPolicy{}, store, nil)

	if _, err := bridge.EvidenceGuard(context.Background(), []string{"alarm-1"}); !errors.Is(err, wantErr) {
		t.Fatalf("EvidenceGuard() error = %v, want %v", err, wantErr)
	}
}
