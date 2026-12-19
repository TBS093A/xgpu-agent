package sysinfo

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

// NetworkInterface describes one active non-loopback IPv4 interface on the host.
// Reported in PUT /agent/v1/self so the backend can group workers by shared network
// fabric and automatically pick the highest-bandwidth interconnect for multi-node gangs.
type NetworkInterface struct {
	Name      string `json:"name"`
	IP        string `json:"ip"`
	CIDR      string `json:"cidr"`
	Subnet    string `json:"subnet"`
	Kind      string `json:"kind"` // infiniband | ethernet | wifi | overlay | virtual
	SpeedMbps int    `json:"speed_mbps,omitempty"`
	IsPrivate bool   `json:"is_private"`
}

type interfaceMeta struct {
	kind        string
	speedMbps   int
	description string
}

var (
	virtualKeywords = []string{
		"docker", "veth", "virbr", "vmnet", "vbox", "vethernet", "hyper-v",
		"wsl", "kube", "cni", "flannel", "cali", "podman", "loopback",
		"virtualbox", "vmware", "teredo", "isatap", "bluetooth", "npcap",
	}
	overlayKeywords = []string{
		"tailscale", "wireguard", "zerotier", "nebula", "openvpn",
		"nordlynx", "mullvad", "proton", "utun", "wintun", "hamachi",
	}
	wifiKeywords = []string{
		"wi-fi", "wifi", "wlan", "wlp", "wireless", "airport", "802.11",
	}
	infinibandKeywords = []string{
		"infiniband", "roce", "mlx", "mellanox",
	}
)

// NetworkInterfaces enumerates active non-loopback IPv4 interfaces with subnet,
// medium classification, and OS-reported link speed (Mbps).
func NetworkInterfaces() []NetworkInterface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	metas := probeAllInterfaceMeta(ifaces)
	var out []NetworkInterface
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		meta := metas[iface.Index]
		if meta.kind == "" && meta.speedMbps == 0 && meta.description == "" {
			meta = probeInterfaceMeta(iface)
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsLinkLocalMulticast() || ip4.IsUnspecified() {
				continue
			}
			ones, bits := ipNet.Mask.Size()
			if bits != 32 || ones <= 0 || ones > 32 {
				continue
			}
			netIP := ip4.Mask(ipNet.Mask)
			subnet := fmt.Sprintf("%s/%d", netIP.String(), ones)
			cidr := fmt.Sprintf("%s/%d", ip4.String(), ones)
			kind := ClassifyInterface(iface.Name, meta.description, ip4, meta.kind)
			out = append(out, NetworkInterface{
				Name:      iface.Name,
				IP:        ip4.String(),
				CIDR:      cidr,
				Subnet:    subnet,
				Kind:      kind,
				SpeedMbps: meta.speedMbps,
				IsPrivate: isPrivateOrCGNAT(ip4),
			})
		}
	}
	SortNetworkInterfaces(out)
	return out
}

// ClassifyInterface categorizes an interface into infiniband, ethernet, wifi, overlay, or virtual.
func ClassifyInterface(name, description string, ip net.IP, osKind string) string {
	lowerName := strings.ToLower(strings.TrimSpace(name))
	lowerDesc := strings.ToLower(strings.TrimSpace(description))
	combined := lowerName + " " + lowerDesc

	if isVirtualInterface(lowerName, lowerDesc) {
		return "virtual"
	}
	if osKind == "infiniband" || hasAnyKeyword(combined, infinibandKeywords) || strings.HasPrefix(lowerName, "ib") {
		return "infiniband"
	}
	if isCGNAT(ip) || osKind == "overlay" || isOverlayName(lowerName, combined) {
		return "overlay"
	}
	if osKind == "wifi" || hasAnyKeyword(combined, wifiKeywords) {
		return "wifi"
	}
	return "ethernet"
}

func isVirtualInterface(lowerName, lowerDesc string) bool {
	if strings.HasPrefix(lowerName, "br-") || strings.HasPrefix(lowerName, "veth") {
		return true
	}
	combined := lowerName + " " + lowerDesc
	return hasAnyKeyword(combined, virtualKeywords)
}

func isOverlayName(lowerName, combined string) bool {
	if strings.HasPrefix(lowerName, "wg") || strings.HasPrefix(lowerName, "zt") ||
		strings.HasPrefix(lowerName, "tun") || strings.HasPrefix(lowerName, "tap") {
		return true
	}
	return hasAnyKeyword(combined, overlayKeywords)
}

func hasAnyKeyword(s string, keywords []string) bool {
	for _, kw := range keywords {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// isCGNAT checks RFC 6598 (100.64.0.0/10), widely used by Tailscale and mesh overlays.
func isCGNAT(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

func isPrivateOrCGNAT(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if isCGNAT(ip4) {
		return true
	}
	return ip4[0] == 10 ||
		(ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) ||
		(ip4[0] == 192 && ip4[1] == 168)
}

func kindPriority(kind string) int {
	switch kind {
	case "infiniband":
		return 5
	case "ethernet":
		return 4
	case "wifi":
		return 3
	case "overlay":
		return 2
	default:
		return 0
	}
}

// SortNetworkInterfaces orders interfaces from fastest/most-preferred physical fabric to virtual.
func SortNetworkInterfaces(ifaces []NetworkInterface) {
	sort.SliceStable(ifaces, func(i, j int) bool {
		pi, pj := kindPriority(ifaces[i].Kind), kindPriority(ifaces[j].Kind)
		if pi != pj {
			return pi > pj
		}
		if ifaces[i].SpeedMbps != ifaces[j].SpeedMbps {
			return ifaces[i].SpeedMbps > ifaces[j].SpeedMbps
		}
		if ifaces[i].Name != ifaces[j].Name {
			return ifaces[i].Name < ifaces[j].Name
		}
		return ifaces[i].IP < ifaces[j].IP
	})
}

// BestNetworkAddress returns the highest-priority non-virtual IPv4 address for fallback registration.
func BestNetworkAddress(ifaces []NetworkInterface) string {
	for _, iface := range ifaces {
		if iface.Kind != "virtual" && iface.IP != "" {
			return iface.IP
		}
	}
	return ""
}

// ParseLinkSpeedMbps parses human-readable speeds like "1 Gbps", "2.5 Gbps", "866.7 Mbps", "1000000000".
func ParseLinkSpeedMbps(raw string) int {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0
	}
	val, err := strconv.ParseFloat(strings.ReplaceAll(fields[0], ",", "."), 64)
	if err != nil || val <= 0 {
		return 0
	}
	unit := ""
	if len(fields) > 1 {
		unit = fields[1]
	}
	switch {
	case strings.HasPrefix(unit, "gb"):
		return int(val*1000 + 0.5)
	case strings.HasPrefix(unit, "mb"):
		return int(val + 0.5)
	case strings.HasPrefix(unit, "kb"):
		return int(val/1000 + 0.5)
	case unit == "bps" || (unit == "" && val >= 1_000_000):
		return int(val/1_000_000 + 0.5)
	default:
		return int(val + 0.5)
	}
}
