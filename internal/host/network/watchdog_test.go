package network

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"go.uber.org/zap"
)

type failingRollbackProvider struct {
	*MockProvider
	failApply bool
}

func (p *failingRollbackProvider) ApplyInterfaceConfig(ctx context.Context, iface string, cfg InterfaceConfig) error {
	if p.failApply {
		return errors.New("simulated apply failure")
	}
	return p.MockProvider.ApplyInterfaceConfig(ctx, iface, cfg)
}

func TestWatchdogBeginConfirm(t *testing.T) {
	tmpDir := t.TempDir()
	provider := NewMockProvider(zap.NewNop())
	watchdog := NewWatchdogManager(tmpDir, provider, zap.NewNop())

	txFile := filepath.Join(tmpDir, TransactionFileName)
	if _, err := os.Stat(txFile); !os.IsNotExist(err) {
		t.Fatalf("expected transaction file not to exist initially")
	}

	state := TransactionState{
		TransactionID: "tx_001",
		InterfaceName: "eth0",
		ConfirmToken:  "test_token_123",
		TargetURL:     "http://192.168.1.50:8080/#settings",
		TimeoutSec:    2,
		RollbackCfg: InterfaceConfig{
			Mode:      "static",
			IPAddress: "192.168.1.100",
		},
	}

	if err := watchdog.BeginTransaction(state); err != nil {
		t.Fatalf("BeginTransaction failed: %v", err)
	}

	// Verify file was written with 0600 permissions
	fi, err := os.Stat(txFile)
	if err != nil {
		t.Fatalf("expected transaction file to exist on disk: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected transaction file perm 0600, got %o", perm)
	}

	active := watchdog.GetActiveTransaction()
	if active == nil || active.TransactionID != "tx_001" {
		t.Fatalf("expected active transaction tx_001, got %v", active)
	}

	// Mutating returned snapshot must not affect stored state.
	active.RollbackCfg.DNS = append(active.RollbackCfg.DNS, "9.9.9.9")
	fresh := watchdog.GetActiveTransaction()
	if len(fresh.RollbackCfg.DNS) != 0 {
		t.Fatalf("GetActiveTransaction did not return a deep copy: %v", fresh.RollbackCfg.DNS)
	}

	// Overlapping BeginTransaction must be rejected with TRANSACTION_IN_PROGRESS.
	if err := watchdog.BeginTransaction(state); apperr.CodeOf(err) != "TRANSACTION_IN_PROGRESS" {
		t.Fatalf("expected TRANSACTION_IN_PROGRESS for overlapping begin, got %v", err)
	}

	// Confirm with empty token must fail
	if err := watchdog.ConfirmTransaction(""); apperr.CodeOf(err) != "INVALID_CONFIRM_TOKEN" {
		t.Fatalf("expected INVALID_CONFIRM_TOKEN for empty token, got %v", err)
	}

	// Confirm with wrong token must fail
	if err := watchdog.ConfirmTransaction("wrong_token"); apperr.CodeOf(err) != "INVALID_CONFIRM_TOKEN" {
		t.Fatalf("expected INVALID_CONFIRM_TOKEN for wrong token, got %v", err)
	}

	// Rollback with empty or wrong token must fail without clearing state
	if err := watchdog.RollbackTransactionWithToken(context.Background(), ""); apperr.CodeOf(err) != "INVALID_CONFIRM_TOKEN" {
		t.Fatalf("expected INVALID_CONFIRM_TOKEN for empty rollback token, got %v", err)
	}
	if err := watchdog.RollbackTransactionWithToken(context.Background(), "wrong_token"); apperr.CodeOf(err) != "INVALID_CONFIRM_TOKEN" {
		t.Fatalf("expected INVALID_CONFIRM_TOKEN for wrong rollback token, got %v", err)
	}

	// Confirm with correct token
	if err := watchdog.ConfirmTransaction("test_token_123"); err != nil {
		t.Fatalf("ConfirmTransaction failed: %v", err)
	}

	// Verify file is removed
	if _, err := os.Stat(txFile); !os.IsNotExist(err) {
		t.Fatalf("expected transaction file to be deleted after confirm")
	}
	if watchdog.GetActiveTransaction() != nil {
		t.Fatalf("expected active transaction to be cleared")
	}
}

func TestWatchdogFailedRollbackRetainsDiskState(t *testing.T) {
	tmpDir := t.TempDir()
	provider := &failingRollbackProvider{MockProvider: NewMockProvider(zap.NewNop()), failApply: true}
	watchdog := NewWatchdogManager(tmpDir, provider, zap.NewNop())

	state := TransactionState{
		TransactionID: "tx_fail_rb",
		InterfaceName: "eth0",
		ConfirmToken:  "tok_rb",
		TimeoutSec:    60,
		RollbackCfg: InterfaceConfig{
			Mode:       modeStatic,
			IPAddress:  "192.168.1.100",
			SubnetMask: "255.255.255.0",
		},
	}

	if err := watchdog.BeginTransaction(state); err != nil {
		t.Fatalf("BeginTransaction failed: %v", err)
	}

	if err := watchdog.RollbackTransactionWithToken(context.Background(), "tok_rb"); err == nil {
		t.Fatalf("expected rollback failure error")
	}

	// Disk file and active state must survive failed rollback for retry / boot recovery.
	txFile := filepath.Join(tmpDir, TransactionFileName)
	if _, err := os.Stat(txFile); err != nil {
		t.Fatalf("expected transaction file to remain on disk after failed rollback: %v", err)
	}
	active := watchdog.GetActiveTransaction()
	if active == nil || active.Status != statusPendingConfirm {
		t.Fatalf("expected active pending_confirm state after failed rollback, got %+v", active)
	}

	// Once provider recovers, retry succeeds and clears state.
	provider.failApply = false
	if err := watchdog.RollbackTransactionWithToken(context.Background(), "tok_rb"); err != nil {
		t.Fatalf("retry rollback failed: %v", err)
	}
	if _, err := os.Stat(txFile); !os.IsNotExist(err) {
		t.Fatalf("expected transaction file to be removed after successful retry")
	}
}

func TestWatchdogTimeoutRollback(t *testing.T) {
	tmpDir := t.TempDir()
	provider := NewMockProvider(zap.NewNop())
	watchdog := NewWatchdogManager(tmpDir, provider, zap.NewNop())

	// Change eth0 first so we can verify timeout rollback restores 192.168.1.100/24.
	if err := provider.ApplyInterfaceConfig(context.Background(), "eth0", InterfaceConfig{
		Mode:       modeStatic,
		IPAddress:  "192.168.1.200",
		SubnetMask: "255.255.255.0",
	}); err != nil {
		t.Fatalf("seed eth0 failed: %v", err)
	}

	state := TransactionState{
		TransactionID: "tx_timeout_test",
		InterfaceName: "eth0",
		ConfirmToken:  "tok_xyz",
		TimeoutSec:    1, // 1 second timeout
		RollbackCfg: InterfaceConfig{
			Mode:       "static",
			IPAddress:  "192.168.1.100",
			SubnetMask: "255.255.255.0",
		},
	}

	if err := watchdog.BeginTransaction(state); err != nil {
		t.Fatalf("BeginTransaction failed: %v", err)
	}

	waitForCondition(t, 3*time.Second, "timeout rollback", func() bool {
		return watchdog.GetActiveTransaction() == nil
	})

	if got := interfaceIPByName(t, provider, "eth0"); got != "192.168.1.100/24" {
		t.Fatalf("expected timeout rollback to restore 192.168.1.100/24, got %s", got)
	}

	txFile := filepath.Join(tmpDir, TransactionFileName)
	if _, err := os.Stat(txFile); !os.IsNotExist(err) {
		t.Fatalf("expected transaction file to be removed after rollback")
	}
}

func TestWatchdogBootAutoRollback(t *testing.T) {
	tmpDir := t.TempDir()
	provider := NewMockProvider(zap.NewNop())

	// Simulate power loss by creating transaction file on disk directly
	state := TransactionState{
		TransactionID: "tx_power_cut",
		Status:        "pending_confirm",
		InterfaceName: "eth0",
		ConfirmToken:  "token_reboot",
		RollbackCfg: InterfaceConfig{
			Mode:       "static",
			IPAddress:  "192.168.1.99",
			SubnetMask: "255.255.255.0",
		},
	}

	watchdog1 := NewWatchdogManager(tmpDir, provider, zap.NewNop())
	if err := watchdog1.BeginTransaction(state); err != nil {
		t.Fatalf("BeginTransaction failed: %v", err)
	}

	// Simulate system restart with new WatchdogManager instance
	watchdog2 := NewWatchdogManager(tmpDir, provider, zap.NewNop())

	// Check on boot
	ctx := context.Background()
	if err := watchdog2.CheckPendingBootTransaction(ctx); err != nil {
		t.Fatalf("CheckPendingBootTransaction failed: %v", err)
	}

	// Verify rollback took effect on provider
	ifaces, err := provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		t.Fatalf("ListPhysicalInterfaces failed: %v", err)
	}
	var eth0 InterfaceInfo
	for _, iface := range ifaces {
		if iface.Name == "eth0" {
			eth0 = iface
			break
		}
	}
	if len(eth0.IPAddresses) == 0 || eth0.IPAddresses[0] != "192.168.1.99/24" {
		t.Fatalf("expected rolled back IP 192.168.1.99/24, got %v", eth0.IPAddresses)
	}

	// File should be cleaned up
	txFile := filepath.Join(tmpDir, TransactionFileName)
	if _, err := os.Stat(txFile); !os.IsNotExist(err) {
		t.Fatalf("expected transaction file to be deleted after boot rollback")
	}
}
