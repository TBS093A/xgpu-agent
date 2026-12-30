//go:build !windows

package agent

import "fmt"

// LaunchDetachedDesktopInstaller is only used for unattended Windows NSIS upgrades when
// supervised by a legacy XGPU Desktop release (< v0.9.0).
func LaunchDetachedDesktopInstaller(installerPath string) error {
	return fmt.Errorf("detached desktop installer launch is not supported on this OS (%s)", installerPath)
}
