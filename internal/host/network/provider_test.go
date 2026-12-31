package network

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestCIDRConversion(t *testing.T) {
	tests := []struct {
		name     string
		ip       string
		mask     string
		expected string
		wantErr  bool
	}{
		{
			name:     "valid /24",
			ip:       "192.168.1.100",
			mask:     "255.255.255.0",
			expected: "192.168.1.100/24",
			wantErr:  false,
		},
		{
			name:     "valid /16",
			ip:       "172.16.0.5",
			mask:     "255.255.0.0",
			expected: "172.16.0.5/16",
			wantErr:  false,
		},
		{
			name:     "valid /8",
			ip:       "10.0.0.1",
			mask:     "255.0.0.0",
			expected: "10.0.0.1/8",
			wantErr:  false,
		},
		{
			name:     "valid /30",
			ip:       "192.168.1.1",
			mask:     "255.255.255.252",
			expected: "192.168.1.1/30",
			wantErr:  false,
		},
		{
			name:    "invalid IP",
			ip:      "999.999.999.999",
			mask:    "255.255.255.0",
			wantErr: true,
		},
		{
			name:    "invalid mask",
			ip:      "192.168.1.100",
			mask:    "255.0.255.0",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := CIDRFromIPAndMask(tt.ip, tt.mask)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil result: %s", res)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, res)
			}

			// Inverse test
			parsedIP, parsedMask, err := ParseCIDRToIPAndMask(res)
			if err != nil {
				t.Fatalf("ParseCIDRToIPAndMask failed: %v", err)
			}
			if parsedIP != tt.ip {
				t.Errorf("parsed IP: expected %s, got %s", tt.ip, parsedIP)
			}
			if parsedMask != tt.mask {
				t.Errorf("parsed mask: expected %s, got %s", tt.mask, parsedMask)
			}
		})
	}
}

func TestMockProviderLifecycle(t *testing.T) {
	ctx := context.Background()
	provider := NewMockProvider(zap.NewNop())

	ifaces, err := provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		t.Fatalf("ListPhysicalInterfaces failed: %v", err)
	}
	if len(ifaces) < 2 {
		t.Fatalf("expected at least 2 mock interfaces, got %d", len(ifaces))
	}

	// Apply static config to eth0
	err = provider.ApplyInterfaceConfig(ctx, "eth0", InterfaceConfig{
		Mode:       "static",
		IPAddress:  "192.168.10.50",
		SubnetMask: "255.255.255.0",
		Gateway:    "192.168.10.1",
		DNS:        []string{"8.8.8.8"},
		SetDefault: true,
	})
	if err != nil {
		t.Fatalf("ApplyInterfaceConfig failed: %v", err)
	}

	// Verify updated state
	updated, err := provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		t.Fatalf("ListPhysicalInterfaces failed: %v", err)
	}
	var eth0 InterfaceInfo
	for _, iface := range updated {
		if iface.Name == "eth0" {
			eth0 = iface
			break
		}
	}
	if eth0.Mode != "static" {
		t.Errorf("expected mode 'static', got %s", eth0.Mode)
	}
	if len(eth0.IPAddresses) == 0 || eth0.IPAddresses[0] != "192.168.10.50/24" {
		t.Errorf("expected IP '192.168.10.50/24', got %v", eth0.IPAddresses)
	}
	if !eth0.IsDefaultGW {
		t.Errorf("expected eth0 to be default gateway")
	}

	// Reset eth0 to maintenance
	err = provider.ResetInterfaceToMaintenance(ctx, "eth0")
	if err != nil {
		t.Fatalf("ResetInterfaceToMaintenance failed: %v", err)
	}

	updated, err = provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		t.Fatalf("ListPhysicalInterfaces failed: %v", err)
	}
	for _, iface := range updated {
		if iface.Name == "eth0" {
			if len(iface.IPAddresses) == 0 || iface.IPAddresses[0] != "192.168.1.168/24" {
				t.Errorf("expected maintenance IP '192.168.1.168/24', got %v", iface.IPAddresses)
			}
		}
	}
}

func TestDetectProviderFallback(t *testing.T) {
	logger := zap.NewNop()
	// Test non-existent custom script falls back
	p := DetectProvider("/path/that/does/not/exist.sh", logger)
	if p == nil {
		t.Fatal("expected provider, got nil")
	}

	// Test valid executable script detected
	tmpDir := t.TempDir()
	scriptFile := filepath.Join(tmpDir, "mock_network_hook.sh")
	if err := os.WriteFile(scriptFile, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	sp := DetectProvider(scriptFile, logger)
	if sp.Name() != ProviderCustomScript {
		t.Errorf("expected %s, got %s", ProviderCustomScript, sp.Name())
	}

	// World-writable script must be rejected.
	if err := os.Chmod(scriptFile, 0o777); err != nil {
		t.Fatal(err)
	}
	if isSafeExecutableScript(scriptFile) {
		t.Errorf("expected world-writable script to be rejected")
	}
	if isSafeExecutableScript("relative/script.sh") {
		t.Errorf("expected relative script path to be rejected")
	}
	if isSafeExecutableScript(tmpDir) {
		t.Errorf("expected directory path to be rejected")
	}
}

func TestProviderBuildersAndValidation(t *testing.T) {
	// buildNmcliModifyArgs trims DNS and rejects leading '-' connection names.
	args, err := buildNmcliModifyArgs("eth0", InterfaceConfig{
		Mode:       modeStatic,
		IPAddress:  "192.168.1.10",
		SubnetMask: "255.255.255.0",
		Gateway:    " 192.168.1.1\n",
		DNS:        []string{" 8.8.8.8 ", "", "1.1.1.1"},
		SetDefault: true,
	})
	if err != nil {
		t.Fatalf("buildNmcliModifyArgs failed: %v", err)
	}
	joined := ""
	for _, a := range args {
		joined += a + "|"
	}
	if joined == "" || len(args) < 10 {
		t.Fatalf("unexpected args: %v", args)
	}
	if _, err := buildNmcliModifyArgs("-badconn", InterfaceConfig{Mode: modeDHCP}); err == nil {
		t.Errorf("expected leading '-' connection name to be rejected")
	}

	// SystemdNetworkdProvider path traversal and INI injection guards.
	sd := &SystemdNetworkdProvider{networkDir: t.TempDir(), logger: zap.NewNop()}
	if _, err := sd.networkFilePath("../evil"); err == nil {
		t.Errorf("expected path traversal iface to be rejected")
	}
	if _, err := buildNetworkFileContent("eth0\n[Route]", InterfaceConfig{Mode: modeDHCP}); err == nil {
		t.Errorf("expected newline injection iface to be rejected")
	}
	content, err := buildNetworkFileContent("eth0", InterfaceConfig{
		Mode:       modeStatic,
		IPAddress:  "192.168.1.10",
		SubnetMask: "255.255.255.0",
		Gateway:    "192.168.1.1\n",
		DNS:        []string{" 8.8.8.8 ", "1.1.1.1"},
		SetDefault: true,
	})
	if err != nil {
		t.Fatalf("buildNetworkFileContent failed: %v", err)
	}
	if want := "Gateway=192.168.1.1\n"; !strings.Contains(content, want) {
		t.Fatalf("expected canonical gateway line %q in %q", want, content)
	}

	// Ping helpers.
	if avg, ok := parseAverageRTT("rtt min/avg/max/mdev = 0.031/0.045/0.060/0.012 ms"); !ok || avg != 0.045 {
		t.Fatalf("unexpected parseAverageRTT result: %v, %v", avg, ok)
	}
	if isValidPingHostname("a..b") || isValidPingHostname("192.168.1.999") || isValidPingHostname("-bad") {
		t.Fatalf("expected malformed hostnames to be rejected")
	}
	if !isValidPingHostname("example.com") {
		t.Fatalf("expected example.com to be valid")
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := writeFileAtomic(target, []byte(`{"ok":true}`), 0o600, 0o700, zap.NewNop()); err != nil {
		t.Fatalf("writeFileAtomic failed: %v", err)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected perm 0600, got %o", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected no leftover temp files, got %d entries", len(entries))
	}
}
