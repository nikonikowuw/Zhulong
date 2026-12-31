package network

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"go.uber.org/zap"
)

const (
	TransactionFileName = "network_transaction.json"
	DefaultTimeoutSec   = 60

	statusPendingConfirm = "pending_confirm"
	statusRollingBack    = "rolling_back"
)

// rollbackTimeout bounds the rollback attempt triggered by the in-memory timer
// or immediate post-apply failure recovery.
const rollbackTimeout = 10 * time.Second

// WatchdogManager coordinates two-phase network configuration rollbacks and disk persistence.
type WatchdogManager struct {
	mu          sync.Mutex
	dataDir     string
	provider    NetworkProvider
	activeState *TransactionState
	timer       *time.Timer
	generation  uint64
	stopped     bool
	cbWG        sync.WaitGroup
	logger      *zap.Logger
}

// NewWatchdogManager creates a new WatchdogManager.
func NewWatchdogManager(dataDir string, provider NetworkProvider, logger *zap.Logger) *WatchdogManager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &WatchdogManager{
		dataDir:  dataDir,
		provider: provider,
		logger:   logger,
	}
}

func (w *WatchdogManager) transactionFilePath() string {
	return filepath.Join(w.dataDir, TransactionFileName)
}

// disarmTimerLocked stops and clears the pending rollback timer. Callers must hold w.mu.
func (w *WatchdogManager) disarmTimerLocked() {
	if w.timer == nil {
		return
	}
	w.timer.Stop()
	w.timer = nil
}

// loadActiveStateLocked loads a pending persisted transaction into memory when absent.
// Callers must hold w.mu.
func (w *WatchdogManager) loadActiveStateLocked() error {
	if w.activeState != nil {
		return nil
	}

	diskState, err := w.readDiskStateLocked()
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			w.logger.Warn("Failed to read network transaction file", zap.Error(err))
		}
		return noPendingTransactionError()
	}
	if diskState == nil || diskState.Status != statusPendingConfirm {
		return noPendingTransactionError()
	}
	w.activeState = diskState
	return nil
}

// clearDiskStateLocked removes the persisted transaction file and best-effort fsyncs its parent directory.
// Callers must hold w.mu.
func (w *WatchdogManager) clearDiskStateLocked() {
	filePath := w.transactionFilePath()
	if err := os.Remove(filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		// A leftover pending_confirm file would trigger an unwanted boot rollback, so it must be visible.
		w.logger.Warn("Failed to remove network transaction file",
			zap.String("path", filePath),
			zap.Error(err))
		return
	}
	if err := syncDir(w.dataDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		w.logger.Warn("Failed to fsync data directory after removing network transaction file",
			zap.String("dir", w.dataDir),
			zap.Error(err))
	}
}

func noPendingTransactionError() error {
	return apperr.New(
		apperr.KindNotFound,
		"NO_PENDING_TRANSACTION",
		"No pending network transaction",
		nil,
	)
}

func invalidConfirmTokenError() error {
	return apperr.New(
		apperr.KindPermissionDenied,
		"INVALID_CONFIRM_TOKEN",
		"Confirmation token is invalid",
		nil,
	)
}

func transactionInProgressError() error {
	return apperr.New(
		apperr.KindConflict,
		"TRANSACTION_IN_PROGRESS",
		"A network configuration transaction is already in progress",
		nil,
	)
}

func tokensMatch(expected, actual string) bool {
	if expected == "" || actual == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) == 1
}

func cloneTransactionState(src *TransactionState) *TransactionState {
	if src == nil {
		return nil
	}
	copied := *src
	currentDNS := src.RollbackCfg.DNS
	copied.RollbackCfg.DNS = append(make([]string, 0, len(currentDNS)), currentDNS...)
	return &copied
}

// BeginTransaction initiates a two-phase transaction, writes state to disk with fsync, and arms rollback timer.
// It rejects overlapping calls when a transaction is already active.
func (w *WatchdogManager) BeginTransaction(state TransactionState) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.loadActiveStateLocked(); err == nil {
		return transactionInProgressError()
	}

	w.disarmTimerLocked()

	state.Status = statusPendingConfirm
	if state.TimeoutSec <= 0 {
		state.TimeoutSec = DefaultTimeoutSec
	}
	state.ExpiresAt = time.Now().Add(time.Duration(state.TimeoutSec) * time.Second)
	if state.RollbackCfg.DNS == nil {
		state.RollbackCfg.DNS = make([]string, 0)
	}

	if err := w.persistStateLocked(state); err != nil {
		return fmt.Errorf("persist network transaction: %w", err)
	}

	w.generation++
	gen := w.generation
	w.stopped = false
	w.activeState = cloneTransactionState(&state)

	timeout := time.Duration(state.TimeoutSec) * time.Second
	txID := state.TransactionID
	w.timer = time.AfterFunc(timeout, func() {
		w.handleTimeout(gen, txID)
	})

	w.logger.Info(
		"Network watchdog transaction armed",
		zap.String("tx_id", state.TransactionID),
		zap.String("interface", state.InterfaceName),
		zap.Int("timeout_sec", state.TimeoutSec),
	)
	return nil
}

// Stop disarms the timer, marks the watchdog stopped, and waits for any in-flight timeout callback to finish.
func (w *WatchdogManager) Stop() {
	w.mu.Lock()
	w.stopped = true
	w.disarmTimerLocked()
	w.mu.Unlock()

	w.cbWG.Wait()
}

// ResetClearTransaction clears any active or persisted transaction during emergency reset.
func (w *WatchdogManager) ResetClearTransaction() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.generation++
	w.disarmTimerLocked()
	w.activeState = nil
	w.clearDiskStateLocked()
}

// ValidatePendingToken verifies token against the active transaction without mutating state,
// returning its transaction ID.
func (w *WatchdogManager) ValidatePendingToken(token string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.loadActiveStateLocked(); err != nil {
		return "", err
	}
	if !tokensMatch(w.activeState.ConfirmToken, token) {
		return "", invalidConfirmTokenError()
	}
	return w.activeState.TransactionID, nil
}

// ActiveTransactionID returns the transaction ID of the currently pending transaction, if any.
func (w *WatchdogManager) ActiveTransactionID() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.loadActiveStateLocked(); err != nil {
		return "", err
	}
	return w.activeState.TransactionID, nil
}

// ConfirmTransaction commits the transaction after verifying a non-empty confirmation token
// in constant time.
func (w *WatchdogManager) ConfirmTransaction(token string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.loadActiveStateLocked(); err != nil {
		return err
	}
	if !tokensMatch(w.activeState.ConfirmToken, token) {
		return invalidConfirmTokenError()
	}
	return w.commitActiveLocked()
}

// ConfirmTransactionByID commits the specified active transaction without a token.
// Callers must have already authenticated the request via a session.
func (w *WatchdogManager) ConfirmTransactionByID(txID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.loadActiveStateLocked(); err != nil {
		return err
	}
	if txID != "" && w.activeState.TransactionID != txID {
		return noPendingTransactionError()
	}
	return w.commitActiveLocked()
}

func (w *WatchdogManager) commitActiveLocked() error {
	if w.activeState.Status == statusRollingBack {
		return transactionInProgressError()
	}

	w.generation++
	w.disarmTimerLocked()
	w.clearDiskStateLocked()

	txID := w.activeState.TransactionID
	iface := w.activeState.InterfaceName
	w.activeState = nil

	w.logger.Info("Network configuration trial confirmed and solidified",
		zap.String("tx_id", txID),
		zap.String("interface", iface))
	return nil
}

// RollbackTransactionWithToken verifies token in constant time before rolling back.
func (w *WatchdogManager) RollbackTransactionWithToken(ctx context.Context, token string) error {
	return w.executeRollback(ctx, "", token, true)
}

// RollbackTransactionByID rolls back the active transaction matching txID (used by session-authenticated
// callers and internal recovery paths).
func (w *WatchdogManager) RollbackTransactionByID(ctx context.Context, txID string) error {
	return w.executeRollback(ctx, txID, "", false)
}

// RollbackTransaction immediately cancels the active trial and rolls back to RollbackCfg.
// Intended for internal callers; external HTTP handlers must verify a token or session.
func (w *WatchdogManager) RollbackTransaction(ctx context.Context) error {
	return w.executeRollback(ctx, "", "", false)
}

func (w *WatchdogManager) executeRollback(ctx context.Context, expectedTxID, token string, verifyToken bool) error {
	w.mu.Lock()
	if err := w.loadActiveStateLocked(); err != nil {
		w.mu.Unlock()
		return err
	}
	if expectedTxID != "" && w.activeState.TransactionID != expectedTxID {
		w.mu.Unlock()
		return noPendingTransactionError()
	}
	if verifyToken && !tokensMatch(w.activeState.ConfirmToken, token) {
		w.mu.Unlock()
		return invalidConfirmTokenError()
	}
	if w.activeState.Status == statusRollingBack {
		w.mu.Unlock()
		return transactionInProgressError()
	}

	w.disarmTimerLocked()
	w.generation++
	gen := w.generation
	w.activeState.Status = statusRollingBack
	state := cloneTransactionState(w.activeState)
	w.mu.Unlock()

	w.logger.Warn(
		"Triggering network rollback to previous safe configuration",
		zap.String("tx_id", state.TransactionID),
		zap.String("interface", state.InterfaceName),
		zap.String("mode", state.RollbackCfg.Mode),
	)

	applyErr := w.provider.ApplyInterfaceConfig(ctx, state.InterfaceName, state.RollbackCfg)

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.generation != gen {
		// Another transition superseded this rollback while provider I/O was running.
		if applyErr != nil {
			return fmt.Errorf("apply rollback configuration: %w", applyErr)
		}
		return nil
	}

	if applyErr != nil {
		// Keep persisted state intact so boot auto-rollback and manual retries remain possible.
		if w.activeState != nil {
			w.activeState.Status = statusPendingConfirm
		}
		return fmt.Errorf("apply rollback configuration: %w", applyErr)
	}

	w.clearDiskStateLocked()
	w.activeState = nil
	return nil
}

// CheckPendingBootTransaction checks on host startup whether an unconfirmed transaction was left from abnormal reboot.
func (w *WatchdogManager) CheckPendingBootTransaction(ctx context.Context) error {
	w.mu.Lock()
	state, err := w.readDiskStateLocked()
	if err != nil {
		w.mu.Unlock()
		if !errors.Is(err, os.ErrNotExist) {
			w.logger.Warn("Failed to read network transaction file on boot", zap.Error(err))
		}
		return nil
	}
	if state == nil || state.Status != statusPendingConfirm {
		w.mu.Unlock()
		return nil
	}

	w.generation++
	gen := w.generation
	rolling := cloneTransactionState(state)
	rolling.Status = statusRollingBack
	w.activeState = rolling
	w.mu.Unlock()

	w.logger.Warn(
		"Discovered unconfirmed network transaction on boot, auto-rolling back to the safe configuration",
		zap.String("tx_id", state.TransactionID),
		zap.String("interface", state.InterfaceName),
		zap.Time("expires_at", state.ExpiresAt),
	)

	applyErr := w.provider.ApplyInterfaceConfig(ctx, state.InterfaceName, state.RollbackCfg)

	w.mu.Lock()
	defer w.mu.Unlock()

	if applyErr != nil {
		if w.generation == gen && w.activeState != nil {
			w.activeState.Status = statusPendingConfirm
		}
		w.logger.Error("Failed to auto-rollback on boot", zap.Error(applyErr))
		return fmt.Errorf("boot auto-rollback: %w", applyErr)
	}

	if w.generation == gen {
		w.clearDiskStateLocked()
		w.activeState = nil
	}
	w.logger.Info("Boot auto-rollback completed successfully; network transaction file cleared")
	return nil
}

// GetActiveTransaction returns a deep copy of the current transaction status.
func (w *WatchdogManager) GetActiveTransaction() *TransactionState {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.loadActiveStateLocked(); err != nil || w.activeState == nil {
		return nil
	}

	return cloneTransactionState(w.activeState)
}

func (w *WatchdogManager) handleTimeout(gen uint64, txID string) {
	w.mu.Lock()
	if w.stopped || w.generation != gen || w.activeState == nil || w.activeState.TransactionID != txID || w.activeState.Status != statusPendingConfirm {
		w.mu.Unlock()
		return
	}
	w.cbWG.Add(1)
	w.mu.Unlock()
	defer w.cbWG.Done()

	w.logger.Warn("Network trial timeout expired without confirmation, rolling back now...",
		zap.String("tx_id", txID))

	ctx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()

	if err := w.RollbackTransactionByID(ctx, txID); err != nil {
		w.logger.Error("Network watchdog rollback failed",
			zap.String("tx_id", txID),
			zap.Error(err))
	}
}

func (w *WatchdogManager) persistStateLocked(state TransactionState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal transaction state: %w", err)
	}

	if err := writeFileAtomic(w.transactionFilePath(), data, 0o600, 0o700, w.logger); err != nil {
		return fmt.Errorf("write transaction file: %w", err)
	}

	return nil
}

func (w *WatchdogManager) readDiskStateLocked() (*TransactionState, error) {
	data, err := os.ReadFile(w.transactionFilePath())
	if err != nil {
		return nil, err
	}

	var state TransactionState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("unmarshal transaction state: %w", err)
	}
	if state.RollbackCfg.DNS == nil {
		state.RollbackCfg.DNS = make([]string, 0)
	}
	return &state, nil
}

// GenerateSecureToken returns a cryptographically secure random hex string.
func GenerateSecureToken(bytesLen int) (string, error) {
	buf := make([]byte, bytesLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
