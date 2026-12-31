package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"go.uber.org/zap"
)

const (
	// applyDelay lets the HTTP response flush before the interface is reconfigured.
	applyDelay = 300 * time.Millisecond

	// applyTimeout bounds the delayed reconfiguration handed to the provider.
	applyTimeout = 20 * time.Second

	// maintenanceInterface is preferred as primary during emergency recovery when present.
	maintenanceInterface = "eth0"
)

// NetworkService orchestrates host network configuration, watchdog transactions, and safety rules.
type NetworkService struct {
	provider           NetworkProvider
	watchdog           *WatchdogManager
	logger             *zap.Logger
	publicPort         string
	urlScheme          string
	mu                 sync.Mutex
	cancelPendingApply context.CancelFunc
	pendingTxID        string
	applyPending       bool
	applyWG            sync.WaitGroup
}

// NewNetworkService creates a new NetworkService.
//
// publicPort is the console port the host listens on; it is only used to build the confirmation
// URL that a client must open after the interface has been reconfigured.
func NewNetworkService(
	provider NetworkProvider,
	watchdog *WatchdogManager,
	publicPort string,
	logger *zap.Logger,
) *NetworkService {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &NetworkService{
		provider:   provider,
		watchdog:   watchdog,
		logger:     logger,
		publicPort: publicPort,
		urlScheme:  "http",
	}
}

// SetTLSEnabled switches the scheme emitted in confirmation URLs between http and https.
func (s *NetworkService) SetTLSEnabled(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if enabled {
		s.urlScheme = "https"
	} else {
		s.urlScheme = "http"
	}
}

func (s *NetworkService) getURLScheme() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.urlScheme == "" {
		return "http"
	}
	return s.urlScheme
}

func errNetworkPermissionDenied() error {
	return apperr.New(
		apperr.KindPermissionDenied,
		"SYSTEM_NETWORK_PERMISSION_DENIED",
		"Insufficient permissions: CAP_NET_ADMIN or root required",
		nil,
	)
}

func errApplyInProgress() error {
	return apperr.New(
		apperr.KindConflict,
		"APPLY_IN_PROGRESS",
		"Network configuration is still being applied",
		nil,
	)
}

// ListInterfaces lists physical interfaces and marks the current one only when the match is unambiguous.
func (s *NetworkService) ListInterfaces(ctx context.Context, origin RequestOrigin) ([]InterfaceInfo, error) {
	ifaces, err := s.provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("list physical interfaces: %w", err)
	}

	for i := range ifaces {
		ifaces[i].IsCurrent = false
	}

	candidates := []struct {
		address  string
		bySubnet bool
	}{
		{address: origin.LocalAddr, bySubnet: false},
		{address: origin.Host, bySubnet: false},
		{address: origin.ClientIP, bySubnet: true},
	}

	for _, candidate := range candidates {
		ip := parseCleanIP(candidate.address)
		isUsableIP := ip != nil && !ip.IsLoopback() && !ip.IsUnspecified()
		if !isUsableIP {
			continue
		}

		if index := findUniqueInterfaceIndex(ifaces, ip, candidate.bySubnet); index >= 0 {
			ifaces[index].IsCurrent = true
			break
		}
	}

	// Guarantee non-nil slices so JSON serialization encodes [] instead of null.
	if ifaces == nil {
		ifaces = make([]InterfaceInfo, 0)
	}
	for i := range ifaces {
		if ifaces[i].IPAddresses == nil {
			ifaces[i].IPAddresses = make([]string, 0)
		}
		if ifaces[i].DNS == nil {
			ifaces[i].DNS = make([]string, 0)
		}
	}

	return ifaces, nil
}

func findUniqueInterfaceIndex(ifaces []InterfaceInfo, address net.IP, bySubnet bool) int {
	matchedIndex := -1
	for index := range ifaces {
		for _, cidr := range ifaces[index].IPAddresses {
			ip, ipNet, err := net.ParseCIDR(cidr)
			if err != nil {
				continue
			}

			matches := ip.Equal(address)
			if bySubnet {
				matches = ipNet.Contains(address)
			}
			if !matches {
				continue
			}

			if matchedIndex >= 0 && matchedIndex != index {
				return -1
			}
			matchedIndex = index
			break
		}
	}
	return matchedIndex
}

// ApplyConfig validates parameters, creates a watchdog transaction, and starts delayed reconfiguration.
func (s *NetworkService) ApplyConfig(
	ctx context.Context,
	iface string,
	cfg InterfaceConfig,
	currentHost string,
) (*ApplyResponse, error) {
	if !s.provider.HasPermission() {
		return nil, errNetworkPermissionDenied()
	}

	if !isValidMode(cfg.Mode) {
		return nil, apperr.New(
			apperr.KindInvalid,
			"INVALID_MODE",
			"Mode must be 'dhcp' or 'static'",
			nil,
		)
	}

	if cfg.Mode == modeStatic {
		canonical, err := validateAndCanonicalizeStaticConfig(cfg)
		if err != nil {
			return nil, err
		}
		cfg = canonical
	} else {
		cfg.IPAddress = ""
		cfg.SubnetMask = ""
		cfg.Gateway = ""
		cfg.DNS = make([]string, 0)
	}

	// Fetch existing interfaces for constraints and rollback backup.
	existing, err := s.provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("read existing interfaces: %w", err)
	}

	var currentTarget *InterfaceInfo
	for i := range existing {
		if existing[i].Name == iface {
			currentTarget = &existing[i]
			break
		}
	}
	if currentTarget == nil {
		return nil, apperr.New(
			apperr.KindNotFound,
			"INTERFACE_NOT_FOUND",
			fmt.Sprintf("Interface %q not found", iface),
			nil,
		)
	}

	if cfg.SetDefault {
		for _, other := range existing {
			if other.Name == iface || !other.IsDefaultGW {
				continue
			}
			return nil, apperr.New(
				apperr.KindConflict,
				"DEFAULT_GATEWAY_CONFLICT",
				fmt.Sprintf("Interface %q is already configured as the default gateway", other.Name),
				nil,
			)
		}
	}

	confirmToken, err := GenerateSecureToken(32)
	if err != nil {
		return nil, fmt.Errorf("generate confirmation token: %w", err)
	}
	txSuffix, err := GenerateSecureToken(4)
	if err != nil {
		return nil, fmt.Errorf("generate transaction id: %w", err)
	}

	txID := fmt.Sprintf("tx_%d_%s", time.Now().Unix(), txSuffix)
	targetURL := computeTargetURLWithScheme(
		s.getURLScheme(),
		cfg,
		currentHost,
		s.publicPort,
		confirmToken,
	)

	txState := TransactionState{
		TransactionID: txID,
		InterfaceName: iface,
		ConfirmToken:  confirmToken,
		TargetURL:     targetURL,
		TimeoutSec:    DefaultTimeoutSec,
		RollbackCfg:   buildRollbackConfig(*currentTarget),
	}

	// Lock s.mu across BeginTransaction and scheduleApply so a concurrent Confirm
	// cannot observe the transaction before applyPending is set.
	s.mu.Lock()
	if err := s.watchdog.BeginTransaction(txState); err != nil {
		s.mu.Unlock()
		var appErr *apperr.Error
		if errors.As(err, &appErr) && appErr.Kind == apperr.KindConflict {
			return nil, err
		}
		return nil, fmt.Errorf("begin watchdog transaction: %w", err)
	}
	s.scheduleApplyLocked(txID, iface, cfg)
	s.mu.Unlock()

	return &ApplyResponse{
		TransactionID: txID,
		TimeoutSec:    DefaultTimeoutSec,
		TargetURL:     targetURL,
		ConfirmToken:  confirmToken,
	}, nil
}

// scheduleApplyLocked runs the reconfiguration after the HTTP response has been written.
// Callers must hold s.mu.
func (s *NetworkService) scheduleApplyLocked(txID, iface string, cfg InterfaceConfig) {
	if s.cancelPendingApply != nil {
		s.cancelPendingApply()
	}
	applyCtx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	s.cancelPendingApply = cancel
	s.pendingTxID = txID
	s.applyPending = true
	s.applyWG.Add(1)

	go func() {
		defer s.applyWG.Done()
		defer func() {
			cancel()
			s.mu.Lock()
			if s.pendingTxID == txID {
				s.applyPending = false
				s.pendingTxID = ""
				s.cancelPendingApply = nil
			}
			s.mu.Unlock()
		}()

		timer := time.NewTimer(applyDelay)
		defer timer.Stop()

		select {
		case <-timer.C:
		case <-applyCtx.Done():
			s.logger.Info("Delayed network reconfiguration cancelled before execution",
				zap.String("tx_id", txID),
				zap.String("interface", iface))
			return
		}

		if applyCtx.Err() != nil {
			return
		}

		s.logger.Info("Applying delayed network reconfiguration...",
			zap.String("tx_id", txID),
			zap.String("interface", iface),
			zap.String("mode", cfg.Mode))

		if err := s.provider.ApplyInterfaceConfig(applyCtx, iface, cfg); err != nil {
			if applyCtx.Err() != nil {
				s.logger.Info("Delayed network reconfiguration cancelled during execution",
					zap.String("tx_id", txID),
					zap.String("interface", iface),
					zap.Error(err))
				return
			}

			s.logger.Error("Delayed network apply failed, rolling back immediately",
				zap.String("tx_id", txID),
				zap.String("interface", iface),
				zap.Error(err))

			rbCtx, rbCancel := context.WithTimeout(context.Background(), rollbackTimeout)
			defer rbCancel()
			if rbErr := s.watchdog.RollbackTransactionByID(rbCtx, txID); rbErr != nil {
				s.logger.Error("Immediate rollback after apply failure also failed; host may be unreachable",
					zap.String("tx_id", txID),
					zap.String("interface", iface),
					zap.Error(rbErr))
			}
		}
	}()
}

// cancelAndWaitPendingApply cancels the pending apply matching txID (or any when txID == "")
// and waits for the goroutine to exit without holding s.mu.
func (s *NetworkService) cancelAndWaitPendingApply(txID string) {
	s.mu.Lock()
	if (txID == "" || s.pendingTxID == txID) && s.cancelPendingApply != nil {
		s.cancelPendingApply()
	}
	s.mu.Unlock()

	s.applyWG.Wait()
}

func (s *NetworkService) isApplyPending(txID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyPending && s.pendingTxID == txID
}

// Stop cancels any pending asynchronous operations, waits for them to finish, and disarms the watchdog timer.
func (s *NetworkService) Stop(ctx context.Context) error {
	s.cancelAndWaitPendingApply("")
	s.watchdog.Stop()
	return nil
}

// HasPermission checks whether the host runtime grants network administration privileges.
func (s *NetworkService) HasPermission() bool {
	return s.provider.HasPermission()
}

// Confirm solidifies the trial network configuration after verifying the confirmation token.
func (s *NetworkService) Confirm(ctx context.Context, token string) error {
	if !s.provider.HasPermission() {
		return errNetworkPermissionDenied()
	}
	txID, err := s.watchdog.ValidatePendingToken(token)
	if err != nil {
		return err
	}
	if s.isApplyPending(txID) {
		return errApplyInProgress()
	}
	return s.watchdog.ConfirmTransaction(token)
}

// ConfirmBySession solidifies the active trial configuration for an already-authenticated session.
func (s *NetworkService) ConfirmBySession(ctx context.Context) error {
	if !s.provider.HasPermission() {
		return errNetworkPermissionDenied()
	}
	txID, err := s.watchdog.ActiveTransactionID()
	if err != nil {
		return err
	}
	if s.isApplyPending(txID) {
		return errApplyInProgress()
	}
	return s.watchdog.ConfirmTransactionByID(txID)
}

// Rollback verifies the confirmation token, cancels any pending delayed apply, and restores the prior configuration.
func (s *NetworkService) Rollback(ctx context.Context, token string) error {
	if !s.provider.HasPermission() {
		return errNetworkPermissionDenied()
	}
	txID, err := s.watchdog.ValidatePendingToken(token)
	if err != nil {
		return err
	}
	s.cancelAndWaitPendingApply(txID)
	return s.watchdog.RollbackTransactionWithToken(ctx, token)
}

// RollbackBySession cancels any pending delayed apply and restores the prior configuration
// for an already-authenticated session.
func (s *NetworkService) RollbackBySession(ctx context.Context) error {
	if !s.provider.HasPermission() {
		return errNetworkPermissionDenied()
	}
	txID, err := s.watchdog.ActiveTransactionID()
	if err != nil {
		return err
	}
	s.cancelAndWaitPendingApply(txID)
	return s.watchdog.RollbackTransactionByID(ctx, txID)
}

// Ping checks reachability of a target host or IP.
func (s *NetworkService) Ping(ctx context.Context, target string) (*PingResponse, error) {
	return PingProbe(ctx, target)
}

// ResetNetwork executes emergency recovery to maintenance IP 192.168.1.168/24 and restores secondary NICs to DHCP.
func (s *NetworkService) ResetNetwork(ctx context.Context) error {
	if !s.provider.HasPermission() {
		return errNetworkPermissionDenied()
	}

	ifaces, err := s.provider.ListPhysicalInterfaces(ctx)
	if err != nil {
		return fmt.Errorf("list interfaces: %w", err)
	}
	if len(ifaces) == 0 {
		return fmt.Errorf("no physical network interfaces found")
	}

	// Abort any in-flight delayed apply before resetting interfaces so it cannot race the recovery.
	s.cancelAndWaitPendingApply("")

	primary := pickPrimaryInterface(ifaces)
	s.logger.Warn("Executing emergency network reset", zap.String("primary_interface", primary))
	if err := s.provider.ResetInterfaceToMaintenance(ctx, primary); err != nil {
		return fmt.Errorf("reset primary interface %s: %w", primary, err)
	}

	// Clear any pending watchdog transaction so the next boot does not undo the emergency reset.
	s.watchdog.ResetClearTransaction()

	// Secondary interfaces are restored to DHCP. A failure here must not abort the recovery,
	// because the primary interface is already on the maintenance address.
	for _, ifc := range ifaces {
		if ifc.Name == primary {
			continue
		}

		s.logger.Info("Restoring secondary interface to DHCP", zap.String("interface", ifc.Name))
		if err := s.provider.ApplyInterfaceConfig(ctx, ifc.Name, InterfaceConfig{Mode: modeDHCP}); err != nil {
			s.logger.Error("Failed to restore secondary interface to DHCP",
				zap.String("interface", ifc.Name),
				zap.Error(err))
		}
	}

	return nil
}

func pickPrimaryInterface(ifaces []InterfaceInfo) string {
	for _, ifc := range ifaces {
		if ifc.Name == maintenanceInterface {
			return maintenanceInterface
		}
	}
	return ifaces[0].Name
}

// OnBootCheck evaluates watchdog transactions on startup.
func (s *NetworkService) OnBootCheck(ctx context.Context) error {
	return s.watchdog.CheckPendingBootTransaction(ctx)
}

// GetTransactionStatus returns active transaction state if any.
func (s *NetworkService) GetTransactionStatus() *TransactionState {
	return s.watchdog.GetActiveTransaction()
}

// buildRollbackConfig captures the current interface state as the configuration to restore.
func buildRollbackConfig(current InterfaceInfo) InterfaceConfig {
	dns := make([]string, 0, len(current.DNS))
	for _, entry := range cleanDNSList(current.DNS) {
		if ip := parseIPv4(entry); ip != nil {
			dns = append(dns, ip.String())
		}
	}

	cfg := InterfaceConfig{
		Mode:       current.Mode,
		Gateway:    strings.TrimSpace(current.Gateway),
		DNS:        dns,
		SetDefault: current.IsDefaultGW,
	}

	if len(current.IPAddresses) == 0 {
		if cfg.Mode == modeStatic {
			// A static interface without an IPv4 CIDR cannot be re-applied as static;
			// fall back to DHCP so rollback remains executable.
			cfg.Mode = modeDHCP
			cfg.Gateway = ""
			cfg.DNS = make([]string, 0)
		}
		return cfg
	}

	if ip, mask, err := ParseCIDRToIPAndMask(current.IPAddresses[0]); err == nil {
		cfg.IPAddress = ip
		cfg.SubnetMask = mask
	} else if cfg.Mode == modeStatic {
		cfg.Mode = modeDHCP
		cfg.Gateway = ""
		cfg.DNS = make([]string, 0)
	}
	return cfg
}

// isValidMode reports whether mode is one of the supported interface configuration modes.
func isValidMode(mode string) bool {
	return mode == modeDHCP || mode == modeStatic
}

func validateStaticConfig(cfg InterfaceConfig) error {
	_, err := validateAndCanonicalizeStaticConfig(cfg)
	return err
}

func validateAndCanonicalizeStaticConfig(cfg InterfaceConfig) (InterfaceConfig, error) {
	ip := parseIPv4(cfg.IPAddress)
	if ip == nil {
		return InterfaceConfig{}, apperr.New(
			apperr.KindInvalid,
			"INVALID_IP_ADDRESS",
			"A valid IPv4 address is required",
			nil,
		)
	}
	if ip.IsLoopback() || ip.IsMulticast() || ip.IsUnspecified() || ip.Equal(net.IPv4bcast) {
		return InterfaceConfig{}, apperr.New(
			apperr.KindInvalid,
			"INVALID_IP_ADDRESS",
			"Loopback, multicast, unspecified, and broadcast addresses are not allowed",
			nil,
		)
	}

	_, mask, _, err := parseIPv4AndMask(cfg.IPAddress, cfg.SubnetMask)
	if err != nil {
		return InterfaceConfig{}, apperr.New(
			apperr.KindInvalid,
			"INVALID_SUBNET_MASK",
			"A valid IPv4 subnet mask is required",
			nil,
		)
	}

	canonical := cfg
	canonical.IPAddress = ip.String()
	canonical.SubnetMask = fmt.Sprintf("%d.%d.%d.%d", mask[0], mask[1], mask[2], mask[3])
	canonical.Gateway = ""

	if trimmedGW := strings.TrimSpace(cfg.Gateway); trimmedGW != "" {
		gwIP := parseIPv4(trimmedGW)
		if gwIP == nil {
			return InterfaceConfig{}, apperr.New(
				apperr.KindInvalid,
				"INVALID_GATEWAY",
				"Gateway must be a valid IPv4 address",
				nil,
			)
		}

		ipNet := net.IPNet{IP: ip.Mask(mask), Mask: mask}
		if !ipNet.Contains(gwIP) {
			return InterfaceConfig{}, apperr.New(
				apperr.KindInvalid,
				"GATEWAY_OUT_OF_SUBNET",
				fmt.Sprintf("Gateway %s does not belong to subnet %s", gwIP.String(), ipNet.String()),
				nil,
			)
		}
		canonical.Gateway = gwIP.String()
	}

	canonicalDNS := make([]string, 0, len(cfg.DNS))
	for _, dns := range cleanDNSList(cfg.DNS) {
		dnsIP := parseIPv4(dns)
		if dnsIP == nil {
			return InterfaceConfig{}, apperr.New(
				apperr.KindInvalid,
				"INVALID_DNS",
				fmt.Sprintf("Invalid DNS IPv4 address %q", dns),
				nil,
			)
		}
		canonicalDNS = append(canonicalDNS, dnsIP.String())
	}
	canonical.DNS = canonicalDNS

	return canonical, nil
}

// computeTargetURL builds the http URL the operator must open to confirm the trial configuration.
func computeTargetURL(cfg InterfaceConfig, currentHost, defaultPort, token string) string {
	return computeTargetURLWithScheme("http", cfg, currentHost, defaultPort, token)
}

// computeTargetURLWithScheme builds the confirmation URL using the active scheme (http or https).
// The port of the incoming request wins; defaultPort covers requests that carry none.
func computeTargetURLWithScheme(scheme string, cfg InterfaceConfig, currentHost, defaultPort, token string) string {
	if scheme != "https" {
		scheme = "http"
	}

	reqHost, reqPort, hasValidHost := parseRequestHost(currentHost)
	port := defaultPort
	if reqPort != "" {
		port = reqPort
	}

	targetHost := "127.0.0.1"
	switch {
	case cfg.Mode == modeStatic && strings.TrimSpace(cfg.IPAddress) != "":
		targetHost = strings.TrimSpace(cfg.IPAddress)
	case hasValidHost:
		targetHost = reqHost
	}

	return settingsURL(scheme, hostWithPort(targetHost, port), token)
}

// parseRequestHost validates an HTTP Host header strictly as an IP literal or hostname
// with an optional numeric port in 1..65535 so untrusted headers cannot inject URL components.
func parseRequestHost(raw string) (host, port string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false
	}

	if strings.ContainsAny(trimmed, "/\\@?# \t\r\n") {
		return "", "", false
	}

	candidateHost := trimmed
	if h, p, err := net.SplitHostPort(trimmed); err == nil {
		portNum, convErr := strconv.Atoi(p)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", "", false
		}
		candidateHost = h
		port = strconv.Itoa(portNum)
	} else {
		// Unbracketed IPv6 literal without port.
		if ip := net.ParseIP(trimmed); ip != nil {
			return ip.String(), "", true
		}
		// Bracketed IPv6 literal without port, e.g. "[::1]".
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			inner := trimmed[1 : len(trimmed)-1]
			if ip := net.ParseIP(inner); ip != nil {
				return ip.String(), "", true
			}
			return "", "", false
		}
		if strings.Contains(trimmed, ":") {
			return "", "", false
		}
	}

	if ip := net.ParseIP(candidateHost); ip != nil {
		return ip.String(), port, true
	}
	if isValidPingHostname(candidateHost) || strings.EqualFold(candidateHost, "localhost") {
		return candidateHost, port, true
	}
	return "", "", false
}

func settingsURL(scheme, host, token string) string {
	query := url.Values{}
	query.Set("confirm_token", token)
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		Path:     "/",
		RawQuery: query.Encode(),
		Fragment: "settings",
	}
	return u.String()
}

// portOf extracts the port from a host:port listen address, returning "" when absent.
func portOf(address string) string {
	_, port, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return ""
	}
	return port
}

// hostWithPort joins host and port safely (handling IPv6 literals via net.JoinHostPort).
func hostWithPort(host, port string) string {
	cleanHost := strings.TrimSpace(host)
	cleanHost = strings.TrimPrefix(strings.TrimSuffix(cleanHost, "]"), "[")
	if port == "" {
		if ip := net.ParseIP(cleanHost); ip != nil && ip.To4() == nil {
			return "[" + cleanHost + "]"
		}
		return cleanHost
	}
	return net.JoinHostPort(cleanHost, port)
}

// parseIPv4 returns the 4-byte form of value, or nil when value is not a valid IPv4 literal.
func parseIPv4(value string) net.IP {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return nil
	}
	return ip.To4()
}

func parseCleanIP(clientIP string) net.IP {
	clean := strings.TrimSpace(clientIP)
	if clean == "" {
		return nil
	}
	if host, _, err := net.SplitHostPort(clean); err == nil {
		clean = host
	}
	return net.ParseIP(clean)
}
