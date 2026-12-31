package network

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"go.uber.org/zap"
)

// ScriptProvider executes an external custom hook script for custom BSP / embedded distributions.
type ScriptProvider struct {
	scriptPath string
	logger     *zap.Logger
}

// NewScriptProvider creates a new ScriptProvider.
func NewScriptProvider(scriptPath string, logger *zap.Logger) *ScriptProvider {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &ScriptProvider{
		scriptPath: scriptPath,
		logger:     logger,
	}
}

func (p *ScriptProvider) Name() ProviderName {
	return ProviderCustomScript
}

func (p *ScriptProvider) IsSupported() bool {
	return p.scriptPath != ""
}

func (p *ScriptProvider) HasPermission() bool {
	return checkLinuxNetworkPermission()
}

func (p *ScriptProvider) ListPhysicalInterfaces(ctx context.Context) ([]InterfaceInfo, error) {
	// A script may answer the 'list' action with its own JSON view of the interfaces.
	cmd := exec.CommandContext(ctx, p.scriptPath, "list")
	stdout := newLimitedBuffer(maxCommandOutputBytes)
	stderr := newLimitedBuffer(maxCommandOutputBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		p.logger.Warn("Custom script list failed, falling back to sysfs reader",
			zap.String("script", p.scriptPath),
			zap.Error(err),
			zap.String("stderr", stderr.String()))
	} else if stdout.Len() > 0 {
		var list []InterfaceInfo
		if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
			p.logger.Warn("Custom script list returned invalid JSON, falling back to sysfs reader",
				zap.String("script", p.scriptPath),
				zap.Error(err))
		} else if len(list) > 0 {
			valid := make([]InterfaceInfo, 0, len(list))
			for _, item := range list {
				if err := validateInterfaceName(item.Name); err != nil {
					p.logger.Warn("Ignoring interface with invalid name from custom script",
						zap.String("script", p.scriptPath),
						zap.String("name", item.Name),
						zap.Error(err))
					continue
				}
				valid = append(valid, item)
			}
			if len(valid) > 0 {
				return valid, nil
			}
		}
	}

	// Fall back to the kernel sysfs reader when the script cannot describe the host.
	return readPhysicalInterfaces(ctx)
}

func (p *ScriptProvider) ApplyInterfaceConfig(ctx context.Context, iface string, cfg InterfaceConfig) error {
	if err := validateInterfaceName(iface); err != nil {
		return err
	}

	var cidr string
	var gateway string
	var dnsList []string
	if cfg.Mode == modeStatic {
		c, err := CIDRFromIPAndMask(cfg.IPAddress, cfg.SubnetMask)
		if err != nil {
			return fmt.Errorf("calculate CIDR: %w", err)
		}
		cidr = c

		if trimmed := strings.TrimSpace(cfg.Gateway); trimmed != "" {
			gwIP := parseIPv4(trimmed)
			if gwIP == nil {
				return fmt.Errorf("invalid IPv4 gateway: %q", cfg.Gateway)
			}
			gateway = gwIP.String()
		}

		for _, entry := range cleanDNSList(cfg.DNS) {
			ip := parseIPv4(entry)
			if ip == nil {
				return fmt.Errorf("invalid IPv4 DNS address: %q", entry)
			}
			dnsList = append(dnsList, ip.String())
		}
	}

	setDefault := "0"
	if cfg.SetDefault {
		setDefault = "1"
	}

	args := []string{
		"apply",
		iface,
		cfg.Mode,
		cidr,
		gateway,
		strings.Join(dnsList, ","),
		setDefault,
	}

	stderr := newLimitedBuffer(maxCommandOutputBytes)
	cmd := exec.CommandContext(ctx, p.scriptPath, args...)
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("custom script %s apply failed: %w, stderr: %s", p.scriptPath, err, stderr.String())
	}

	p.logger.Info("Custom hook script applied interface configuration successfully",
		zap.String("script", p.scriptPath),
		zap.String("interface", iface))
	return nil
}

func (p *ScriptProvider) ResetInterfaceToMaintenance(ctx context.Context, iface string) error {
	if err := validateInterfaceName(iface); err != nil {
		return err
	}

	stderr := newLimitedBuffer(maxCommandOutputBytes)
	cmd := exec.CommandContext(
		ctx,
		p.scriptPath,
		"reset",
		iface,
	)
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("custom script %s reset failed: %w, stderr: %s", p.scriptPath, err, stderr.String())
	}

	p.logger.Warn("Custom hook script reset interface to maintenance mode",
		zap.String("script", p.scriptPath),
		zap.String("interface", iface))
	return nil
}
