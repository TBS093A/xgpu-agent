//go:build windows

package sysinfo

import (
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"strings"
	"time"
)

type winNetAdapter struct {
	Name                 string `json:"Name"`
	InterfaceIndex       int    `json:"InterfaceIndex"`
	InterfaceDescription string `json:"InterfaceDescription"`
	LinkSpeed            string `json:"LinkSpeed"`
	NdisPhysicalMedium   int    `json:"NdisPhysicalMedium"`
}

func probeAllInterfaceMeta(_ []net.Interface) map[int]interfaceMeta {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		"powershell.exe",
		"-NoProfile",
		"-NonInteractive",
		"-Command",
		"Get-NetAdapter | Where-Object {$_.Status -eq 'Up'} | Select-Object Name,InterfaceIndex,InterfaceDescription,LinkSpeed,NdisPhysicalMedium | ConvertTo-Json -Compress",
	)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseWindowsNetAdapters(out)
}

func parseWindowsNetAdapters(raw []byte) map[int]interfaceMeta {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	var adapters []winNetAdapter
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &adapters); err != nil {
			return nil
		}
	} else {
		var single winNetAdapter
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil
		}
		adapters = []winNetAdapter{single}
	}
	res := make(map[int]interfaceMeta, len(adapters))
	for _, a := range adapters {
		kind := ""
		switch a.NdisPhysicalMedium {
		case 9: // NdisPhysicalMediumNative802_11
			kind = "wifi"
		case 14: // NdisPhysicalMedium802_3
			kind = "ethernet"
		}
		res[a.InterfaceIndex] = interfaceMeta{
			kind:        kind,
			speedMbps:   ParseLinkSpeedMbps(a.LinkSpeed),
			description: a.InterfaceDescription,
		}
	}
	return res
}

func probeInterfaceMeta(_ net.Interface) interfaceMeta {
	return interfaceMeta{}
}
