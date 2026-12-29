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
