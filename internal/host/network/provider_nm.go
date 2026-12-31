package network

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"go.uber.org/zap"
)

// NetworkManagerProvider manages network configuration through the Linux NetworkManager CLI (nmcli).
type NetworkManagerProvider struct {
	logger *zap.Logger
}

// NewNetworkManagerProvider creates a new NetworkManagerProvider.
func NewNetworkManagerProvider(logger *zap.Logger) *NetworkManagerProvider {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &NetworkManagerProvider{logger: logger}
}

func (p *NetworkManagerProvider) Name() ProviderName {
	return ProviderNetworkManager
}

func (p *NetworkManagerProvider) IsSupported() bool {
	_, err := exec.LookPath("nmcli")
	return err == nil
}

func (p *NetworkManagerProvider) HasPermission() bool {
	return checkLinuxNetworkPermission()
}

func (p *NetworkManagerProvider) ListPhysicalInterfaces(ctx context.Context) ([]InterfaceInfo, error) {
	return readPhysicalInterfaces(ctx)
}

func (p *NetworkManagerProvider) ApplyInterfaceConfig(ctx context.Context, iface string, cfg InterfaceConfig) error {
	if err := validateInterfaceName(iface); err != nil {
		return err
	}

	connName, err := p.getOrCreateConnection(ctx, iface)
	if err != nil {
		return err
	}

	args, err := buildNmcliModifyArgs(connName, cfg)
	if err != nil {
		return err
	}

	if err := p.runNmcli(ctx, args...); err != nil {
		return fmt.Errorf("modify connection %s to %s: %w", connName, cfg.Mode, err)
	}

	if err := p.runNmcli(
		ctx,
		"con",
		"up",
		connName,
	); err != nil {
		return fmt.Errorf("activate connection %s: %w", connName, err)
	}

	p.logger.Info("NetworkManager applied interface config successfully",
		zap.String("interface", iface),
		zap.String("mode", cfg.Mode))
	return nil
}

// buildNmcliModifyArgs translates an InterfaceConfig into a single `nmcli con mod` argument list.
// DHCP is the default branch; static overrides the address related properties.
func buildNmcliModifyArgs(connName string, cfg InterfaceConfig) ([]string, error) {
	method := "auto"
	var (
		addresses string
		gateway   string
		dns       string
	)

	if cfg.Mode == modeStatic {
		cidr, err := CIDRFromIPAndMask(cfg.IPAddress, cfg.SubnetMask)
		if err != nil {
			return nil, fmt.Errorf("calculate CIDR: %w", err)
		}
		method = "manual"
		addresses = cidr
		gateway = strings.TrimSpace(cfg.Gateway)
		if gateway != "" {
			if gwIP := parseIPv4(gateway); gwIP == nil {
				return nil, fmt.Errorf("invalid IPv4 gateway: %q", cfg.Gateway)
			} else {
				gateway = gwIP.String()
			}
		}
		dnsEntries := cleanDNSList(cfg.DNS)
		for i, entry := range dnsEntries {
			ip := parseIPv4(entry)
			if ip == nil {
				return nil, fmt.Errorf("invalid IPv4 DNS address: %q", entry)
			}
			dnsEntries[i] = ip.String()
		}
		dns = strings.Join(dnsEntries, " ")
	}

	if strings.HasPrefix(connName, "-") {
		return nil, fmt.Errorf("invalid NetworkManager connection name %q: must not start with '-'", connName)
	}

	neverDefault := "yes"
	if cfg.SetDefault {
		neverDefault = "no"
	}

	return []string{
		"con", "mod", connName,
		"ipv4.method", method,
		"ipv4.addresses", addresses,
		"ipv4.gateway", gateway,
		"ipv4.dns", dns,
		"ipv4.never-default", neverDefault,
	}, nil
}

func (p *NetworkManagerProvider) ResetInterfaceToMaintenance(ctx context.Context, iface string) error {
	if err := validateInterfaceName(iface); err != nil {
		return err
	}

	connName, err := p.getOrCreateConnection(ctx, iface)
	if err != nil {
		return err
	}

	args := []string{
		"con", "mod", connName,
		"ipv4.method", "manual",
		"ipv4.addresses", "192.168.1.168/24",
		"ipv4.gateway", "",
		"ipv4.dns", "",
		"ipv4.never-default", "yes",
	}
	if err := p.runNmcli(ctx, args...); err != nil {
		return fmt.Errorf("reset %s to maintenance mode: %w", connName, err)
	}

	if err := p.runNmcli(
		ctx,
		"con",
		"up",
		connName,
	); err != nil {
		return fmt.Errorf("up %s: %w", connName, err)
	}

	p.logger.Warn("NetworkManager interface reset to factory maintenance IP 192.168.1.168/24",
		zap.String("interface", iface))
	return nil
}

func (p *NetworkManagerProvider) getOrCreateConnection(ctx context.Context, iface string) (string, error) {
	out, err := p.runNmcliOutput(
		ctx,
		"-g",
		"GENERAL.CONNECTION",
		"device",
		"show",
		iface,
	)
	conn := strings.TrimSpace(out)
	if err == nil && conn != "" && conn != "--" {
		if strings.HasPrefix(conn, "-") {
			return "", fmt.Errorf("invalid NetworkManager connection name %q: must not start with '-'", conn)
		}
		return conn, nil
	}

	checkOut, checkErr := p.runNmcliOutput(
		ctx,
		"-g",
		"NAME",
		"con",
		"show",
		iface,
	)
	if checkErr == nil && strings.TrimSpace(checkOut) == iface {
		return iface, nil
	}

	if err := p.runNmcli(
		ctx,
		"con",
		"add",
		"type",
		"ethernet",
		"ifname",
		iface,
		"con-name",
		iface,
	); err != nil {
		return "", fmt.Errorf("create connection for %s: %w", iface, err)
	}
	return iface, nil
}

func (p *NetworkManagerProvider) runNmcliOutput(ctx context.Context, args ...string) (string, error) {
	stdout := newLimitedBuffer(maxCommandOutputBytes)
	stderr := newLimitedBuffer(maxCommandOutputBytes)
	cmd := exec.CommandContext(ctx, "nmcli", args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("nmcli %s failed: %w, stderr: %s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

func (p *NetworkManagerProvider) runNmcli(ctx context.Context, args ...string) error {
	_, err := p.runNmcliOutput(ctx, args...)
	return err
}
