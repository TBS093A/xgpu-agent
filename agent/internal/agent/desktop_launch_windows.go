//go:build windows

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	winDetachedProcess = 0x00000008
	winCreateNoWindow  = 0x08000000
)

// LaunchDetachedDesktopInstaller writes a self-contained PowerShell script beside the verified
// installer and launches it detached so Windows executes NSIS /S without cmd.exe quoting issues
// and relaunches XGPU Desktop from its exact install path (even custom directories).
func LaunchDetachedDesktopInstaller(installerPath string) error {
	cleanInstaller := filepath.Clean(installerPath)
	if !filepath.IsAbs(cleanInstaller) {
		return fmt.Errorf("desktop installer path must be absolute: %q", installerPath)
	}
	scriptPath, logPath := desktopUpgradeScriptPaths(cleanInstaller)
	scriptBody, err := buildWindowsDesktopUpgradePS1(cleanInstaller, logPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o600); err != nil {
		return fmt.Errorf("write desktop upgrade script: %w", err)
	}
	cmd := exec.Command(
		"powershell.exe",
		"-NoProfile",
		"-NonInteractive",
		"-WindowStyle", "Hidden",
		"-ExecutionPolicy", "Bypass",
		"-File", scriptPath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: winDetachedProcess | winCreateNoWindow,
	}
	return cmd.Start()
}
