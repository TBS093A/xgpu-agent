//go:build !linux && !windows

package sysinfo

import "net"

func probeAllInterfaceMeta(_ []net.Interface) map[int]interfaceMeta {
	return nil
}

func probeInterfaceMeta(_ net.Interface) interfaceMeta {
	return interfaceMeta{}
}
