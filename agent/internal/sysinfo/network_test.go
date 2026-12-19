package sysinfo

import (
	"net"
	"testing"
)

func TestClassifyInterfaceAndSorting(t *testing.T) {
	ifaces := []NetworkInterface{
		{Name: "vEthernet (WSL)", IP: "172.24.0.1", Subnet: "172.24.0.0/20", Kind: ClassifyInterface("vEthernet (WSL)", "Hyper-V Virtual Ethernet Adapter", net.ParseIP("172.24.0.1"), ""), SpeedMbps: 10000},
		{Name: "tailscale0", IP: "100.88.1.4", Subnet: "100.64.0.0/10", Kind: ClassifyInterface("tailscale0", "", net.ParseIP("100.88.1.4"), ""), SpeedMbps: 0},
		{Name: "Wi-Fi", IP: "192.168.1.42", Subnet: "192.168.1.0/24", Kind: ClassifyInterface("Wi-Fi", "Intel(R) Wi-Fi 6 AX201", net.ParseIP("192.168.1.42"), "wifi"), SpeedMbps: 867},
		{Name: "Ethernet", IP: "192.168.1.50", Subnet: "192.168.1.0/24", Kind: ClassifyInterface("Ethernet", "Realtek PCIe 2.5GbE", net.ParseIP("192.168.1.50"), "ethernet"), SpeedMbps: 2500},
		{Name: "ib0", IP: "10.200.0.1", Subnet: "10.200.0.0/24", Kind: ClassifyInterface("ib0", "Mellanox ConnectX-6", net.ParseIP("10.200.0.1"), "infiniband"), SpeedMbps: 100000},
	}

	if ifaces[0].Kind != "virtual" {
		t.Fatalf("expected virtual, got %s", ifaces[0].Kind)
	}
	if ifaces[1].Kind != "overlay" {
		t.Fatalf("expected overlay, got %s", ifaces[1].Kind)
	}
	if ifaces[2].Kind != "wifi" {
		t.Fatalf("expected wifi, got %s", ifaces[2].Kind)
	}
	if ifaces[3].Kind != "ethernet" {
		t.Fatalf("expected ethernet, got %s", ifaces[3].Kind)
	}
	if ifaces[4].Kind != "infiniband" {
		t.Fatalf("expected infiniband, got %s", ifaces[4].Kind)
	}

	SortNetworkInterfaces(ifaces)
	wantOrder := []string{"ib0", "Ethernet", "Wi-Fi", "tailscale0", "vEthernet (WSL)"}
	for i, want := range wantOrder {
		if ifaces[i].Name != want {
			t.Fatalf("index %d: got %s, want %s", i, ifaces[i].Name, want)
		}
	}
	if got := BestNetworkAddress(ifaces); got != "10.200.0.1" {
		t.Fatalf("BestNetworkAddress got %s, want 10.200.0.1", got)
	}
}

func TestParseLinkSpeedMbps(t *testing.T) {
	cases := map[string]int{
		"1 Gbps":       1000,
		"2.5 Gbps":     2500,
		"10 Gbps":      10000,
		"866.7 Mbps":   867,
		"100 Mbps":     100,
		"1000000000":   1000,
		"0 bps":        0,
		"disconnected": 0,
	}
	for raw, want := range cases {
		if got := ParseLinkSpeedMbps(raw); got != want {
			t.Errorf("ParseLinkSpeedMbps(%q) = %d, want %d", raw, got, want)
		}
	}
}
