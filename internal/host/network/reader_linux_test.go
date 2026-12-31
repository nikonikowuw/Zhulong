//go:build linux

package network

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestIsEthernetLikeInterface(t *testing.T) {
	tests := []struct {
		name     string
		linkType string
		want     bool
	}{
		{name: "ethernet", linkType: strconv.Itoa(unix.ARPHRD_ETHER), want: true},
		{name: "CAN", linkType: strconv.Itoa(unix.ARPHRD_CAN), want: false},
		{name: "invalid type", linkType: "not-a-number", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			interfacePath := t.TempDir()
			if err := os.WriteFile(filepath.Join(interfacePath, "type"), []byte(tt.linkType), 0o600); err != nil {
				t.Fatalf("write interface type: %v", err)
			}

			if got := isEthernetLikeInterface(interfacePath); got != tt.want {
				t.Errorf("isEthernetLikeInterface() = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("missing type", func(t *testing.T) {
		if isEthernetLikeInterface(t.TempDir()) {
			t.Error("isEthernetLikeInterface() = true for a missing type file, want false")
		}
	})
}

func TestLinuxNetworkParsers(t *testing.T) {
	if got := parseHexIP("0101A8C0"); got != "192.168.1.1" {
		t.Fatalf("parseHexIP() = %q, want 192.168.1.1", got)
	}
	if got := parseHexIP("bad"); got != "" {
		t.Fatalf("parseHexIP(bad) = %q, want empty", got)
	}

	resolv := "# comment\nnameserver 8.8.8.8\nnameserver 2001:4860:4860::8888\nnameserver 1.1.1.1\n; ignore\n"
	dns := parseResolvDNSContent(bufio.NewScanner(strings.NewReader(resolv)))
	if len(dns) != 2 || dns[0] != "8.8.8.8" || dns[1] != "1.1.1.1" {
		t.Fatalf("expected only IPv4 nameservers, got %v", dns)
	}

	if !isSystemdNetworkStatic("[Network]\nAddress=192.168.1.10/24\n") {
		t.Fatalf("expected static systemd config to be detected")
	}
	if isSystemdNetworkStatic("[Network]\n# Address=192.168.1.10/24\nDHCP=ipv4\n") {
		t.Fatalf("expected commented Address / DHCP=ipv4 not to be detected as static")
	}
	if isSystemdNetworkStatic("[Network]\nAddress=192.168.1.10/24\nDHCP=true\n") {
		t.Fatalf("expected DHCP=true not to be detected as static")
	}

	if !isNMConnectionStatic("[ipv4]\nmethod=manual\n") {
		t.Fatalf("expected NM ipv4 method=manual to be detected as static")
	}
	if isNMConnectionStatic("[ipv6]\nmethod=manual\n[ipv4]\nmethod=auto\n") {
		t.Fatalf("expected NM ipv6 manual + ipv4 auto not to be detected as static")
	}
	if isNMConnectionStatic("[ipv4]\n# method=manual\nmethod=auto\n") {
		t.Fatalf("expected commented method=manual not to be detected as static")
	}
}
