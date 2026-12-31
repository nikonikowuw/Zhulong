package app

import (
	"crypto/tls"
	"fmt"

	"github.com/nikonikowuw/Zhulong/internal/platform/tlscert"
)

// EnsureSelfSignedCert delegates to platform/tlscert for host-level callers.
func EnsureSelfSignedCert(dataDir string) (string, string, error) {
	return tlscert.EnsureSelfSignedCert(dataDir)
}

// BuildTLSConfig constructs a *tls.Config based on the application's Config.
// Returns (nil, nil) if TLSMode is "off" or empty.
func BuildTLSConfig(config Config) (*tls.Config, error) {
	if err := ValidateTLSConfig(config.TLSMode, config.TLSCertFile, config.TLSKeyFile); err != nil {
		return nil, err
	}
	switch config.TLSMode {
	case "", "off":
		return nil, nil
	case "manual":
		cert, err := tls.LoadX509KeyPair(config.TLSCertFile, config.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load manual TLS key pair: %w", err)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}, nil
	default: // "auto" (validated above)
		certPath, keyPath, err := tlscert.EnsureSelfSignedCert(config.DataDir)
		if err != nil {
			return nil, fmt.Errorf("ensure self-signed certificate: %w", err)
		}
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("load self-signed TLS key pair: %w", err)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}, nil
	}
}
