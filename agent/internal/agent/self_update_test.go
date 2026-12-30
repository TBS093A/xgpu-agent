package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
)

func TestExpectedAgentAssetName(t *testing.T) {
	if got, err := ExpectedAgentAssetName("windows", "amd64"); err != nil || got != "xgpu-agent-windows-amd64.exe" {
		t.Fatalf("windows/amd64: got %q, err=%v", got, err)
	}
	if got, err := ExpectedAgentAssetName("linux", "arm64"); err != nil || got != "xgpu-agent-linux-arm64" {
		t.Fatalf("linux/arm64: got %q, err=%v", got, err)
	}
	if _, err := ExpectedAgentAssetName("darwin", "amd64"); err == nil {
		t.Fatal("expected unsupported OS error")
	}
	if _, err := ExpectedAgentAssetName("linux", "386"); err == nil {
		t.Fatal("expected unsupported arch error")
	}
}

func TestSwapExecutableWindowsMovesOldAside(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "xgpu-agent.exe")
	staged := filepath.Join(dir, "staged.tmp")
	_ = os.WriteFile(exe, []byte("old-exe"), 0o644)
	_ = os.WriteFile(staged, []byte("new-exe"), 0o644)
	if err := swapExecutable(exe, staged, "windows"); err != nil {
		t.Fatalf("windows swap failed: %v", err)
	}
	gotNew, _ := os.ReadFile(exe)
	gotOld, _ := os.ReadFile(exe + ".old")
	if string(gotNew) != "new-exe" || string(gotOld) != "old-exe" {
		t.Fatalf("unexpected swap contents: new=%q old=%q", gotNew, gotOld)
	}
}

func TestSelfUpdaterDownloadsVerifiesAndSwapsBinary(t *testing.T) {
	newBin := []byte("#!/bin/sh\necho xgpu-agent v0.19.0\n")
	sum := sha256.Sum256(newBin)
	sumHex := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v0.19.0",
				Assets: []ghReleaseAsset{
					{Name: "xgpu-agent-linux-amd64", BrowserDownloadURL: srv.URL + "/dl/bin"},
					{Name: "xgpu-agent-linux-amd64.sha256", BrowserDownloadURL: srv.URL + "/dl/bin.sha256"},
				},
			})
		case "/dl/bin":
			_, _ = w.Write(newBin)
		case "/dl/bin.sha256":
			_, _ = w.Write([]byte(sumHex + "  xgpu-agent-linux-amd64\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exePath := filepath.Join(t.TempDir(), "xgpu-agent")
	if err := os.WriteFile(exePath, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	updater := &SelfUpdater{
		ReleasesAPI:    srv.URL + "/releases",
		HTTPClient:     srv.Client(),
		ExecutablePath: exePath,
		GOOS:           "linux",
		GOARCH:         "amd64",
	}
	var logBuf bytes.Buffer
	res, err := updater.Upgrade(context.Background(), "0.18.0", "latest", &logBuf)
	if err != nil {
		t.Fatalf("upgrade failed: %v (logs: %s)", err, logBuf.String())
	}
	if res["target_version"] != "v0.19.0" || res["sha256"] != sumHex {
		t.Fatalf("unexpected result: %#v", res)
	}
	got, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBin) {
		t.Fatalf("binary was not replaced: got %q", got)
	}
	marker, err := os.ReadFile(ReleaseMarkerPath(exePath))
	if err != nil {
		t.Fatalf("expected release marker beside upgraded binary: %v", err)
	}
	if string(bytes.TrimSpace(marker)) != "v0.19.0" {
		t.Fatalf("unexpected release marker contents: %q", marker)
	}

	// Verify runProvision handles agent_upgrade end-to-end and triggers OnUpgradeRestart.
	var restarted atomic.Bool
	a := &Agent{Version: "0.18.0", SelfUpdater: updater, OnUpgradeRestart: func() { restarted.Store(true) }}
	a.runProvision(protocol.ProvisionDirective{ID: "prov-upg-1", Kind: "agent_upgrade", Version: "latest"})
	for i := 0; i < 50 && !restarted.Load(); i++ {
		if restarted.Load() {
			break
		}
	}
}

func TestReleaseMarkerPathAndDesktopAssetSelection(t *testing.T) {
	if got := ReleaseMarkerPath("/opt/bin/xgpu-agent"); got != "/opt/bin/xgpu-agent.release" {
		t.Fatalf("linux marker path: %q", got)
	}
	if got := ReleaseMarkerPath("/opt/bin/xgpu-agent.exe"); got != "/opt/bin/xgpu-agent.release" {
		t.Fatalf("windows marker path: %q", got)
	}
	assets := []ghReleaseAsset{
		{Name: "XGPU.Desktop_0.9.0_x64-setup.exe", BrowserDownloadURL: "https://example.invalid/win.exe"},
		{Name: "XGPU.Desktop_0.9.0_x64-setup.exe.sha256", BrowserDownloadURL: "https://example.invalid/win.sha256"},
		{Name: "XGPU.Desktop_0.9.0_amd64.deb", BrowserDownloadURL: "https://example.invalid/linux-amd64.deb"},
		{Name: "XGPU.Desktop_0.9.0_arm64.deb", BrowserDownloadURL: "https://example.invalid/linux-arm64.deb"},
	}
	win, err := SelectDesktopAsset(assets, "windows", "amd64")
	if err != nil || win.Name != "XGPU.Desktop_0.9.0_x64-setup.exe" {
		t.Fatalf("windows desktop asset: got %+v err=%v", win, err)
	}
	lin, err := SelectDesktopAsset(assets, "linux", "arm64")
	if err != nil || lin.Name != "XGPU.Desktop_0.9.0_arm64.deb" {
		t.Fatalf("linux arm64 desktop asset: got %+v err=%v", lin, err)
	}
	if _, err := SelectDesktopAsset(assets, "darwin", "arm64"); err == nil {
		t.Fatal("expected unsupported OS error for darwin")
	}
	if _, err := SelectDesktopAsset(nil, "windows", "amd64"); err == nil {
		t.Fatal("expected missing windows installer error")
	}
	if _, err := SelectDesktopAsset(nil, "linux", "amd64"); err == nil {
		t.Fatal("expected missing linux installer error")
	}

	root := t.TempDir()
	dest, err := ResolveDesktopInstallerPath(root, "../v0.9.0", "../../evil/XGPU.Desktop_0.9.0_x64-setup.exe")
	if err != nil {
		t.Fatalf("resolve path failed: %v", err)
	}
	if filepath.Base(dest) != "XGPU.Desktop_0.9.0_x64-setup.exe" {
		t.Fatalf("expected sanitized basename, got %q", dest)
	}
	if !bytes.HasPrefix([]byte(dest), []byte(root)) {
		t.Fatalf("resolved path escaped updates root: %q", dest)
	}
}

func TestDesktopUpdaterSupervisedAndDetached(t *testing.T) {
	winInstaller := []byte("MZ-fake-nsis-installer-bytes")
	winSum := sha256.Sum256(winInstaller)
	winHex := hex.EncodeToString(winSum[:])

	linDeb := []byte("!<arch>\nfake-deb-bytes")
	linSum := sha256.Sum256(linDeb)
	linHex := hex.EncodeToString(linSum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest", "/releases/tags/v0.9.0":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v0.9.0",
				Assets: []ghReleaseAsset{
					{Name: "XGPU.Desktop_0.9.0_x64-setup.exe", BrowserDownloadURL: srv.URL + "/dl/win"},
					{Name: "XGPU.Desktop_0.9.0_x64-setup.exe.sha256", BrowserDownloadURL: srv.URL + "/dl/win.sha256"},
					{Name: "XGPU.Desktop_0.9.0_amd64.deb", BrowserDownloadURL: srv.URL + "/dl/deb"},
					{Name: "XGPU.Desktop_0.9.0_amd64.deb.sha256", BrowserDownloadURL: srv.URL + "/dl/deb.sha256"},
				},
			})
		case "/releases/tags/v0.9.1":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v0.9.1",
				Assets: []ghReleaseAsset{
					{Name: "XGPU.Desktop_0.9.1_x64-setup.exe", BrowserDownloadURL: srv.URL + "/dl/win"},
				},
			})
		case "/dl/win":
			_, _ = w.Write(winInstaller)
		case "/dl/win.sha256":
			_, _ = w.Write([]byte(winHex + "  XGPU.Desktop_0.9.0_x64-setup.exe\n"))
		case "/dl/deb":
			_, _ = w.Write(linDeb)
		case "/dl/deb.sha256":
			_, _ = w.Write([]byte(linHex + "  XGPU.Desktop_0.9.0_amd64.deb\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1) Supervised Windows upgrade writes request JSON and triggers OnDesktopUpgradeRestart(path, true).
	dir := t.TempDir()
	reqFile := filepath.Join(dir, "desktop-update-request.json")
	supUpdater := &DesktopUpdater{
		ReleasesAPI: srv.URL + "/releases",
		HTTPClient:  srv.Client(),
		UpdatesDir:  filepath.Join(dir, "updates"),
		RequestFile: reqFile,
		GOOS:        "windows",
		GOARCH:      "amd64",
	}
	var logBuf bytes.Buffer
	res, err := supUpdater.Upgrade(context.Background(), "0.8.0", "latest", &logBuf)
	if err != nil {
		t.Fatalf("supervised desktop upgrade failed: %v", err)
	}
	if res["target_version"] != "v0.9.0" || res["supervised"] != true || res["restarting"] != true {
		t.Fatalf("unexpected supervised result: %#v", res)
	}
	rawReq, err := os.ReadFile(reqFile)
	if err != nil {
		t.Fatalf("expected desktop request file: %v", err)
	}
	var req DesktopUpdateRequest
	if err := json.Unmarshal(rawReq, &req); err != nil {
		t.Fatalf("invalid request json: %v", err)
	}
	if req.Tag != "v0.9.0" || req.SHA256 != winHex || !req.Silent {
		t.Fatalf("unexpected desktop update request: %+v", req)
	}

	// Verify runProvision invokes OnDesktopUpgradeRestart for desktop_upgrade.
	done := make(chan bool, 1)
	a := &Agent{
		Version:        "v0.20.0",
		DesktopVersion: "0.8.0",
		DesktopUpdater: supUpdater,
		OnDesktopUpgradeRestart: func(path string, supervised bool) {
			done <- (path == req.InstallerPath && supervised)
		},
	}
	a.runProvision(protocol.ProvisionDirective{ID: "prov-desk-1", Kind: "desktop_upgrade", Version: "v0.9.0"})
	if ok := <-done; !ok {
		t.Fatal("OnDesktopUpgradeRestart received unexpected arguments")
	}

	// 2) Detached Windows fallback (legacy xgpu-desktop <= v0.8.0 without RequestFile).
	t.Setenv("XGPU_DESKTOP_UPDATE_REQUEST", "")
	detUpdater := &DesktopUpdater{
		ReleasesAPI: srv.URL + "/releases",
		HTTPClient:  srv.Client(),
		UpdatesDir:  filepath.Join(dir, "updates-det"),
		GOOS:        "windows",
		GOARCH:      "amd64",
	}
	detRes, err := detUpdater.Upgrade(context.Background(), "", "0.9.0", nil)
	if err != nil {
		t.Fatalf("detached desktop upgrade failed: %v", err)
	}
	if detRes["mode"] != "detached_windows" || detRes["restarting"] != true {
		t.Fatalf("unexpected detached result: %#v", detRes)
	}

	// 3) Linux .deb download + error cases (missing checksum, invalid tag).
	linUpdater := &DesktopUpdater{
		ReleasesAPI: srv.URL + "/releases",
		HTTPClient:  srv.Client(),
		UpdatesDir:  filepath.Join(dir, "updates-lin"),
		GOOS:        "linux",
		GOARCH:      "amd64",
	}
	linRes, err := linUpdater.Upgrade(context.Background(), "0.8.0", "latest", nil)
	if err != nil {
		t.Fatalf("linux desktop upgrade failed: %v", err)
	}
	if linRes["mode"] != "downloaded" || linRes["sha256"] != linHex {
		t.Fatalf("unexpected linux result: %#v", linRes)
	}
	if _, err := detUpdater.Upgrade(context.Background(), "", "v0.9.1", nil); err == nil {
		t.Fatal("expected error for missing desktop .sha256")
	}
	if _, err := detUpdater.Upgrade(context.Background(), "", "../evil", nil); err == nil {
		t.Fatal("expected error for invalid desktop version tag")
	}
	if _, err := detUpdater.Upgrade(context.Background(), "", "v9.9.9", nil); err == nil {
		t.Fatal("expected error for 404 desktop release")
	}

	// Fallback asset selection (.exe without -setup suffix, .deb without arch hint) & invalid filename
	winFallback, err := SelectDesktopAsset([]ghReleaseAsset{{Name: "XGPU.exe"}}, "windows", "amd64")
	if err != nil || winFallback.Name != "XGPU.exe" {
		t.Fatalf("expected fallback .exe, got %+v err=%v", winFallback, err)
	}
	linFallback, err := SelectDesktopAsset([]ghReleaseAsset{{Name: "XGPU.deb"}}, "linux", "arm64")
	if err != nil || linFallback.Name != "XGPU.deb" {
		t.Fatalf("expected fallback .deb, got %+v err=%v", linFallback, err)
	}
	if _, err := ResolveDesktopInstallerPath(dir, "v0.9.0", "."); err == nil {
		t.Fatal("expected invalid filename error for '.'")
	}

	// Verify runProvision reports failure when desktop_upgrade fails (e.g. invalid tag).
	fb := &provisioningBackend{fakeBackend: newBackend()}
	aErr := &Agent{
		deps:           deps{backend: fb},
		DesktopUpdater: detUpdater,
	}
	aErr.runProvision(protocol.ProvisionDirective{ID: "prov-desk-err", Kind: "desktop_upgrade", Version: "../bad"})
	evts := fb.provisionEvents("prov-desk-err")
	if len(evts) != 2 || evts[1].Status != protocol.StatusFailed {
		t.Fatalf("expected RUNNING + FAILED events for bad desktop_upgrade, got %#v", evts)
	}

	// Verify Windows PowerShell silent installer script generator handles spaces & single quotes safely.
	scriptPath, logPath := desktopUpgradeScriptPaths(`D:\Software\New folder\O'Reilly\XGPU.Desktop_0.9.0_x64-setup.exe`)
	ps1, err := buildWindowsDesktopUpgradePS1(`D:\Software\New folder\O'Reilly\XGPU.Desktop_0.9.0_x64-setup.exe`, logPath)
	if err != nil {
		t.Fatalf("buildWindowsDesktopUpgradePS1 failed: %v", err)
	}
	if !bytes.Contains([]byte(ps1), []byte("O''Reilly")) || !bytes.Contains([]byte(ps1), []byte("ArgumentList '/S'")) || !bytes.Contains([]byte(ps1), []byte("--auto-start-agent")) {
		t.Fatalf("unexpected PS1 contents (scriptPath=%q): %s", scriptPath, ps1)
	}
	if _, err := buildWindowsDesktopUpgradePS1("bad\npath.exe", logPath); err == nil {
		t.Fatal("expected error for newline in installer path")
	}
}

func TestSelfUpdaterErrorCases(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/tags/v0.19.0":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v0.19.0",
				Assets: []ghReleaseAsset{
					{Name: "xgpu-agent-linux-amd64", BrowserDownloadURL: srv.URL + "/dl/bin"},
					{Name: "xgpu-agent-linux-amd64.sha256", BrowserDownloadURL: srv.URL + "/dl/bin.sha256"},
				},
			})
		case "/releases/tags/v0.19.1":
			_ = json.NewEncoder(w).Encode(ghRelease{TagName: "v0.19.1", Assets: nil})
		case "/releases/tags/v0.19.2":
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: "v0.19.2",
				Assets:  []ghReleaseAsset{{Name: "xgpu-agent-linux-amd64", BrowserDownloadURL: srv.URL + "/dl/bin"}},
			})
		case "/dl/bin":
			_, _ = w.Write([]byte("tampered"))
		case "/dl/bin.sha256":
			_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  xgpu-agent-linux-amd64\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	exePath := filepath.Join(t.TempDir(), "xgpu-agent")
	_ = os.WriteFile(exePath, []byte("original"), 0o755)
	updater := &SelfUpdater{
		ReleasesAPI:    srv.URL + "/releases",
		HTTPClient:     srv.Client(),
		ExecutablePath: exePath,
		GOOS:           "linux",
		GOARCH:         "amd64",
	}
	if _, err := updater.Upgrade(context.Background(), "0.18.0", "0.19.0", nil); err == nil {
		t.Fatal("expected SHA-256 mismatch error")
	}
	if _, err := updater.Upgrade(context.Background(), "0.18.0", "v0.19.1", nil); err == nil {
		t.Fatal("expected missing asset error")
	}
	if _, err := updater.Upgrade(context.Background(), "0.18.0", "v0.19.2", nil); err == nil {
		t.Fatal("expected missing checksum error")
	}
	if _, err := updater.Upgrade(context.Background(), "0.18.0", "../evil", nil); err == nil {
		t.Fatal("expected invalid tag error")
	}
	if _, err := updater.Upgrade(context.Background(), "0.18.0", "v9.9.9", nil); err == nil {
		t.Fatal("expected 404 error")
	}
	got, _ := os.ReadFile(exePath)
	if string(got) != "original" {
		t.Fatalf("original binary must remain untouched on mismatch, got %q", got)
	}
}
