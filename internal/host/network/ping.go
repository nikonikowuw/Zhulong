package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
)

const (
	// Worst-case `ping -c 2 -W 1` takes ~3s (1s timeout + 1s interval + 1s timeout).
	pingProbeTimeout = 4 * time.Second
	maxHostnameLen   = 253
)

var (
	rttRegex       = regexp.MustCompile(`(?:rtt|round-trip)[^=]*=\s*[\d.]+/([\d.]+)/`)
	hostLabelRegex = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	allDigitsRegex = regexp.MustCompile(`^[0-9]+$`)
)

func isValidPingHostname(host string) bool {
	if len(host) == 0 || len(host) > maxHostnameLen || strings.Contains(host, "..") {
		return false
	}
	labels := strings.Split(host, ".")
	allNumeric := true
	for _, label := range labels {
		if !hostLabelRegex.MatchString(label) {
			return false
		}
		if !allDigitsRegex.MatchString(label) {
			allNumeric = false
		}
	}
	// Reject malformed dotted-numeric literals like "192.168.1.999".
	return !allNumeric
}

// PingProbe performs a lightweight reachability test to the specified target.
func PingProbe(ctx context.Context, target string) (*PingResponse, error) {
	cleanTarget := strings.TrimSpace(target)
	if cleanTarget == "" {
		return nil, apperr.New(
			apperr.KindInvalid,
			"INVALID_TARGET",
			"Target host or IP address is required",
			nil,
		)
	}

	// Reject flags or leading/trailing dots/hyphens before command invocation.
	if strings.HasPrefix(cleanTarget, "-") {
		return nil, apperr.New(
			apperr.KindInvalid,
			"INVALID_TARGET",
			"Invalid target format",
			nil,
		)
	}

	// Accept an IP literal or a plain hostname so untrusted input cannot become a CLI option.
	isIP := net.ParseIP(cleanTarget) != nil
	isHostname := isValidPingHostname(cleanTarget)
	if !isIP && !isHostname {
		return nil, apperr.New(
			apperr.KindInvalid,
			"INVALID_TARGET",
			"Invalid target format",
			nil,
		)
	}

	probeCtx, cancel := context.WithTimeout(ctx, pingProbeTimeout)
	defer cancel()

	args := []string{"-c", "2", "-W", "1", cleanTarget}
	if runtime.GOOS == "darwin" {
		args = []string{"-c", "2", "-t", "1", cleanTarget}
	}

	start := time.Now()
	stdout := newLimitedBuffer(maxCommandOutputBytes)
	cmd := exec.CommandContext(probeCtx, "ping", args...)
	cmd.Stdout = stdout

	// A non-zero exit code from ping means "unreachable"; surface cancellation or missing binary.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("ping binary not found: %w", err)
		}
		return &PingResponse{Reachable: false, RTTMs: 0}, nil
	}

	// Fall back to half the wall clock for two probes when the output format is not recognized.
	rtt := float64(time.Since(start).Milliseconds()) / 2.0
	if average, ok := parseAverageRTT(stdout.String()); ok {
		rtt = average
	}

	return &PingResponse{Reachable: true, RTTMs: rtt}, nil
}

// parseAverageRTT extracts the average round-trip time in milliseconds from ping output.
func parseAverageRTT(output string) (float64, bool) {
	matches := rttRegex.FindStringSubmatch(output)
	if len(matches) < 2 {
		return 0, false
	}

	value, err := strconv.ParseFloat(matches[1], 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
