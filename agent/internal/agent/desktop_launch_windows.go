//go:build windows

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	winDetachedProcess = 0x00000008
	winCreateNoWindow  = 0x08000000
)

// LaunchDetachedDesktopInstaller spawns a detached Windows helper that waits briefly, closes the
// running XGPU Desktop tray process, runs the SHA-256-verified NSIS installer silently (/S), and
// relaunches XGPU Desktop with --auto-start-agent.
func LaunchDetachedDesktopInstaller(installerPath string) error {
	cleanInstaller := filepath.Clean(installerPath)
	if !filepath.IsAbs(cleanInstaller) {
		return fmt.Errorf("desktop installer path must be absolute: %q", installerPath)
	}
	// Reject cmd.exe metacharacters defensively (path was constructed by ResolveDesktopInstallerPath).
	if strings.ContainsAny(cleanInstaller, "\"&|<>^%\r\n") {
		return fmt.Errorf("unsafe characters in desktop installer path: %q", cleanInstaller)
	}
	localAppData := os.Getenv("LOCALAPPDATA")
	relaunchExe := filepath.Join(localAppData, "XGPU Desktop", "xgpu-desktop.exe")
	if localAppData == "" {
		relaunchExe = ""
	}
	script := fmt.Sprintf(
		`timeout /t 2 /nobreak >NUL & taskkill /F /IM xgpu-desktop.exe >NUL 2>&1 & "%s" /S`,
		cleanInstaller,
	)
	if relaunchExe != "" && !strings.ContainsAny(relaunchExe, "\"&|<>^%\r\n") {
		script += fmt.Sprintf(` & start "" "%s" --auto-start-agent`, relaunchExe)
	}
	cmd := exec.Command("cmd.exe", "/C", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: winDetachedProcess | winCreateNoWindow,
	}
	return cmd.Start()
}
