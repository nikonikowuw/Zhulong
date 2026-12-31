package app

import (
	"testing"
)

func TestBuildTLSConfigModes(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Off / empty mode
	tlsCfg, err := BuildTLSConfig(Config{TLSMode: "off"})
	if err != nil || tlsCfg != nil {
		t.Fatalf("expected nil tlsConfig for mode 'off', got %v, err: %v", tlsCfg, err)
	}
	tlsCfg, err = BuildTLSConfig(Config{TLSMode: ""})
	if err != nil || tlsCfg != nil {
		t.Fatalf("expected nil tlsConfig for empty mode, got %v, err: %v", tlsCfg, err)
	}

	// 2. Auto mode
	tlsCfg, err = BuildTLSConfig(Config{
		TLSMode: "auto",
		DataDir: tempDir,
	})
	if err != nil {
		t.Fatalf("BuildTLSConfig with auto failed: %v", err)
	}
	if tlsCfg == nil || len(tlsCfg.Certificates) == 0 {
		t.Fatal("expected non-empty certificates in auto TLS config")
	}

	// 3. Manual mode with valid files
	certPath, keyPath, err := EnsureSelfSignedCert(tempDir)
	if err != nil {
		t.Fatalf("EnsureSelfSignedCert failed: %v", err)
	}
	tlsCfgManual, err := BuildTLSConfig(Config{
		TLSMode:     "manual",
		TLSCertFile: certPath,
		TLSKeyFile:  keyPath,
	})
	if err != nil {
		t.Fatalf("BuildTLSConfig with manual failed: %v", err)
	}
	if tlsCfgManual == nil || len(tlsCfgManual.Certificates) == 0 {
		t.Fatal("expected non-empty certificates in manual TLS config")
	}

	// 4. Manual mode with missing files
	_, err = BuildTLSConfig(Config{
		TLSMode:     "manual",
		TLSCertFile: "",
		TLSKeyFile:  "",
	})
	if err == nil {
		t.Fatal("expected error for manual mode with empty cert/key files")
	}

	// 5. Invalid mode
	_, err = BuildTLSConfig(Config{
		TLSMode: "unknown_mode",
	})
	if err == nil {
		t.Fatal("expected error for unknown tls_mode")
	}
}
