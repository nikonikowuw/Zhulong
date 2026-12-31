package network

import (
	"fmt"
	"net"
	"strings"
	"time"
)

// Supported interface configuration modes.
const (
	modeDHCP   = "dhcp"
	modeStatic = "static"
)

// RequestOrigin carries the addresses a request arrived on, used to identify the serving interface.
type RequestOrigin struct {
	LocalAddr string // Local socket address of the accepted connection, e.g. "192.168.1.100:8000"
	Host      string // Host header of the request, e.g. "192.168.1.100:8000"
	ClientIP  string // Remote peer address, matched by subnet only
}

// InterfaceInfo describes the operational and configuration state of a physical network interface.
type InterfaceInfo struct {
	Name        string   `json:"name"`        // Interface identifier, e.g. "eth0"
	MAC         string   `json:"mac"`         // Physical MAC address, e.g. "52:54:00:12:34:56"
	LinkUp      bool     `json:"linkUp"`      // Carrier status (cable plugged in)
	Mode        string   `json:"mode"`        // "dhcp" or "static"
	IPAddresses []string `json:"ipAddresses"` // Assigned IPv4 addresses with CIDR prefix, e.g. ["192.168.1.100/24"]
	Gateway     string   `json:"gateway"`     // Configured gateway address, or empty
	DNS         []string `json:"dns"`         // Configured DNS servers
	IsDefaultGW bool     `json:"isDefaultGw"` // True if interface hosts default route (0.0.0.0/0)
	IsCurrent   bool     `json:"isCurrent"`   // True only when the request maps unambiguously to this interface
}

// InterfaceConfig contains parameters to reconfigure a network interface.
type InterfaceConfig struct {
	Mode       string   `json:"mode" binding:"required,oneof=dhcp static"`
	IPAddress  string   `json:"ipAddress"`  // Required when mode is "static", e.g. "192.168.1.100"
	SubnetMask string   `json:"subnetMask"` // Required when mode is "static", e.g. "255.255.255.0"
	Gateway    string   `json:"gateway"`    // Optional gateway address, e.g. "192.168.1.1"
	DNS        []string `json:"dns"`        // DNS servers list
	SetDefault bool     `json:"setDefault"` // Designate this interface as default gateway
}

// ApplyResponse is returned when an interface configuration has been accepted for two-phase trial.
type ApplyResponse struct {
	TransactionID string `json:"transactionId"`
	TimeoutSec    int    `json:"timeoutSec"`
	TargetURL     string `json:"targetUrl"`
	ConfirmToken  string `json:"confirmToken"`
}

// ConfirmRequest specifies confirmation parameters.
type ConfirmRequest struct {
	Token string `json:"token"`
}

// RollbackRequest specifies manual rollback parameters.
type RollbackRequest struct {
	Token string `json:"token"`
}

// PingRequest specifies a target host/IP for ping connectivity probe.
type PingRequest struct {
	Target string `json:"target" binding:"required"`
}

// PingResponse contains the connectivity probe result.
type PingResponse struct {
	Reachable bool    `json:"reachable"`
	RTTMs     float64 `json:"rttMs"`
}

// TransactionState represents the persisted watchdog transaction state machine.
type TransactionState struct {
	TransactionID string          `json:"transactionId"`
	Status        string          `json:"status"` // "pending_confirm", "rolling_back"
	InterfaceName string          `json:"interfaceName"`
	ConfirmToken  string          `json:"confirmToken"`
	TargetURL     string          `json:"targetUrl"`
	TimeoutSec    int             `json:"timeoutSec"`
	ExpiresAt     time.Time       `json:"expiresAt"`
	RollbackCfg   InterfaceConfig `json:"rollbackConfig"`
}

// maxInterfaceNameLen matches Linux IFNAMSIZ - 1.
const maxInterfaceNameLen = 15

// validateInterfaceName ensures an interface name cannot be used for path traversal,
// CLI option injection (leading '-'), or INI/newline injection.
func validateInterfaceName(iface string) error {
	if iface == "" || len(iface) > maxInterfaceNameLen {
		return fmt.Errorf("invalid interface name %q", iface)
	}
	if strings.HasPrefix(iface, "-") {
		return fmt.Errorf("invalid interface name %q: must not start with '-'", iface)
	}
	if strings.Contains(iface, "..") {
		return fmt.Errorf("invalid interface name %q: must not contain '..'", iface)
	}
	for _, r := range iface {
		isValid := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.'
		if !isValid {
			return fmt.Errorf("invalid interface name %q: contains disallowed character %q", iface, r)
		}
	}
	return nil
}

// parseIPv4AndMask validates an IPv4 address and contiguous non-/0 subnet mask, returning
// the 4-byte IP and its net.IPMask.
func parseIPv4AndMask(ipStr, maskStr string) (net.IP, net.IPMask, int, error) {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil || ip.To4() == nil {
		return nil, nil, 0, fmt.Errorf("invalid IPv4 address: %q", ipStr)
	}
	ip4 := ip.To4()

	maskIP := net.ParseIP(strings.TrimSpace(maskStr))
	if maskIP == nil || maskIP.To4() == nil {
		return nil, nil, 0, fmt.Errorf("invalid IPv4 subnet mask: %q", maskStr)
	}

	maskBytes := maskIP.To4()
	mask := net.IPv4Mask(
		maskBytes[0],
		maskBytes[1],
		maskBytes[2],
		maskBytes[3],
	)
	ones, bits := mask.Size()
	if bits != 32 || ones == 0 {
		return nil, nil, 0, fmt.Errorf("invalid IPv4 subnet mask bits: %q", maskStr)
	}

	return ip4, mask, ones, nil
}

// CIDRFromIPAndMask converts an IPv4 address and subnet mask string into CIDR notation (e.g. "192.168.1.100/24").
func CIDRFromIPAndMask(ipStr, maskStr string) (string, error) {
	ip4, _, ones, err := parseIPv4AndMask(ipStr, maskStr)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%d", ip4.String(), ones), nil
}

// ParseCIDRToIPAndMask splits a CIDR string (e.g. "192.168.1.100/24") into IP address and subnet mask string.
func ParseCIDRToIPAndMask(cidr string) (string, string, error) {
	ip, ipNet, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		return "", "", fmt.Errorf("invalid CIDR %q: %w", cidr, err)
	}
	if ip.To4() == nil {
		return "", "", fmt.Errorf("only IPv4 is supported: %q", cidr)
	}

	mask := ipNet.Mask
	if len(mask) == 16 {
		mask = mask[12:16]
	}
	maskStr := fmt.Sprintf("%d.%d.%d.%d", mask[0], mask[1], mask[2], mask[3])
	return ip.String(), maskStr, nil
}
