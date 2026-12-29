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
	"testing"
)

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
}

func TestSelfUpdaterRejectsChecksumMismatch(t *testing.T) {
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
	got, _ := os.ReadFile(exePath)
	if string(got) != "original" {
		t.Fatalf("original binary must remain untouched on mismatch, got %q", got)
	}
}
