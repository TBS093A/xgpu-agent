//go:build linux

package sysinfo

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func probeAllInterfaceMeta(_ []net.Interface) map[int]interfaceMeta {
	return nil
}

func probeInterfaceMeta(iface net.Interface) interfaceMeta {
	base := filepath.Join("/sys/class/net", iface.Name)
	var meta interfaceMeta

	if raw, err := os.ReadFile(filepath.Join(base, "speed")); err == nil {
		if mbps, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && mbps > 0 {
			meta.speedMbps = mbps
		}
	}

	if _, err := os.Stat(filepath.Join(base, "wireless")); err == nil {
		meta.kind = "wifi"
		return meta
	}

	if raw, err := os.ReadFile(filepath.Join(base, "type")); err == nil {
		switch strings.TrimSpace(string(raw)) {
		case "32": // ARPHRD_INFINIBAND
			meta.kind = "infiniband"
		case "65534", "65535": // ARPHRD_NONE (WireGuard / TUN)
			meta.kind = "overlay"
		}
	}
	return meta
}
