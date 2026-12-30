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
	// Win32 CreateProcess flags: NEVER combine DETACHED_PROCESS (0x8) with CREATE_NO_WINDOW
	// (0x08000000) — they are mutually exclusive and cause console apps like powershell.exe to
	// fail initialization immediately before executing line 1 of the script.
	winCreateNewProcessGroup = 0x00000200
	winCreateNoWindow        = 0x08000000
)

func resolvePowerShellExe() string {
	if root := os.Getenv("SystemRoot"); root != "" {
		candidate := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "powershell.exe"
}

// LaunchDetachedDesktopInstaller writes a self-contained PowerShell script beside the verified
// installer and launches it hidden in its own process group so Windows executes NSIS /S cleanly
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
		resolvePowerShellExe(),
		"-NoProfile",
		"-NonInteractive",
		"-WindowStyle", "Hidden",
		"-ExecutionPolicy", "Bypass",
		"-File", scriptPath,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: winCreateNewProcessGroup | winCreateNoWindow,
	}
	return cmd.Start()
}
