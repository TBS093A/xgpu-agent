package agent

import (
	"fmt"
	"path/filepath"
	"strings"
)

// psSingleQuote safely quotes a literal string for PowerShell single-quoted literals.
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// buildWindowsDesktopUpgradePS1 builds a self-contained PowerShell script that:
//  1. Captures the running xgpu-desktop / XGPU Desktop executable path (works with custom install dirs).
//  2. Stops XGPU Desktop cleanly so the NSIS installer can overwrite it.
//  3. Runs the SHA-256-verified NSIS installer silently (/S) via native Start-Process.
//  4. Relaunches XGPU Desktop with --auto-start-agent.
func buildWindowsDesktopUpgradePS1(installerPath, logPath string) (string, error) {
	if strings.ContainsAny(installerPath, "\r\n") {
		return "", fmt.Errorf("invalid newline in desktop installer path: %q", installerPath)
	}
	if strings.ContainsAny(logPath, "\r\n") {
		return "", fmt.Errorf("invalid newline in desktop upgrade log path: %q", logPath)
	}
	installerLit := psSingleQuote(installerPath)
	logLit := psSingleQuote(logPath)
	lines := []string{
		"$ErrorActionPreference = 'Continue'",
		fmt.Sprintf("$log = %s", logLit),
		fmt.Sprintf("$installer = %s", installerLit),
		`"[$(Get-Date -Format o)] Starting silent XGPU Desktop upgrade: $installer" | Out-File -FilePath $log -Encoding utf8`,
		"Start-Sleep -Seconds 2",
		"$proc = Get-Process -Name 'xgpu-desktop','XGPU Desktop' -ErrorAction SilentlyContinue | Select-Object -First 1",
		"$exe = $null",
		"if ($proc) { try { $exe = $proc.Path } catch {} }",
		"$fallback1 = Join-Path $env:LOCALAPPDATA 'XGPU Desktop\\xgpu-desktop.exe'",
		"$fallback2 = Join-Path $env:LOCALAPPDATA 'XGPU Desktop\\XGPU Desktop.exe'",
		"if (-not $exe) { if (Test-Path -LiteralPath $fallback1) { $exe = $fallback1 } elseif (Test-Path -LiteralPath $fallback2) { $exe = $fallback2 } else { $exe = $fallback1 } }",
		`"[$(Get-Date -Format o)] Detected desktop exe: $exe" | Out-File -FilePath $log -Append -Encoding utf8`,
		"Stop-Process -Name 'xgpu-desktop','XGPU Desktop' -Force -ErrorAction SilentlyContinue",
		"Start-Sleep -Seconds 2",
		"$p = Start-Process -FilePath $installer -ArgumentList '/S' -Wait -PassThru",
		`"[$(Get-Date -Format o)] Installer exit code: $($p.ExitCode)" | Out-File -FilePath $log -Append -Encoding utf8`,
		"$launch = $null",
		"if ($exe -and (Test-Path -LiteralPath $exe)) { $launch = $exe }",
		"elseif (Test-Path -LiteralPath $fallback1) { $launch = $fallback1 }",
		"elseif (Test-Path -LiteralPath $fallback2) { $launch = $fallback2 }",
		"if ($launch) {",
		`  "[$(Get-Date -Format o)] Relaunching $launch --auto-start-agent" | Out-File -FilePath $log -Append -Encoding utf8`,
		"  Start-Process -FilePath $launch -ArgumentList '--auto-start-agent'",
		"} else {",
		`  "[$(Get-Date -Format o)] Warning: could not locate XGPU Desktop exe to relaunch" | Out-File -FilePath $log -Append -Encoding utf8`,
		"}",
	}
	return strings.Join(lines, "\r\n") + "\r\n", nil
}

func desktopUpgradeScriptPaths(installerPath string) (scriptPath, logPath string) {
	dir := filepath.Dir(installerPath)
	return filepath.Join(dir, "apply-desktop-upgrade.ps1"), filepath.Join(dir, "apply-desktop-upgrade.log")
}
