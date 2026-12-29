package runner

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
)

func buildTestZip(t *testing.T, entries map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

func buildTestTarGz(t *testing.T, entries map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, content := range entries {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

func TestToolInstallerZipInstallVerifyAndNativeResolve(t *testing.T) {
	blenderZip, blenderSHA := buildTestZip(t, map[string]string{
		"blender-4.2.23-windows-x64/blender.exe": "fake-blender-binary",
	})
	ffmpegZip, ffmpegSHA := buildTestZip(t, map[string]string{
		"ffmpeg-n8.1/bin/ffmpeg.exe": "fake-ffmpeg-binary",
	})
	checksumsBody := ffmpegSHA + "  ffmpeg-n8.1-latest-win64-gpl-8.1.zip\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/blender/blender-4.2.23-windows-x64.zip":
			_, _ = w.Write(blenderZip)
		case "/ffmpeg/checksums.sha256":
			_, _ = w.Write([]byte(checksumsBody))
		case "/ffmpeg/ffmpeg-n8.1-latest-win64-gpl-8.1.zip":
			_, _ = w.Write(ffmpegZip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	n.LookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	n.EnableTools(workDir)
	n.ToolInstaller = &ToolInstaller{
		Root:                n.ToolsDir,
		HTTPClient:          srv.Client(),
		BlenderDownloadBase: srv.URL + "/blender/",
		FFmpegDownloadBase:  srv.URL + "/ffmpeg/",
		GOOS:                "windows",
		GOARCH:              "amd64",
		OverrideArchives: map[string]pinnedArchive{
			"blender:windows/amd64": {
				version:  BlenderVersion,
				filename: "blender-4.2.23-windows-x64.zip",
				sha256:   blenderSHA,
			},
		},
	}

	var out bytes.Buffer
	res, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionInstallTools,
		Tools: []string{"blender", "ffmpeg"},
	}, &out)
	if err != nil {
		t.Fatalf("install_tools failed: %v\nlog:\n%s", err, out.String())
	}
	tools := res["tools"].(map[string]string)
	if !strings.HasSuffix(tools["blender"], "blender.exe") {
		t.Fatalf("unexpected blender path: %q", tools["blender"])
	}
	if !strings.HasSuffix(tools["ffmpeg"], "ffmpeg.exe") {
		t.Fatalf("unexpected ffmpeg path: %q", tools["ffmpeg"])
	}

	// Managed tools must now resolve immediately via Native.resolveExecutable without restart.
	if got, err := n.resolveExecutable("blender", nil); err != nil || got != tools["blender"] {
		t.Fatalf("resolveExecutable(blender) = %q, %v; want %q", got, err, tools["blender"])
	}
	if got, err := n.resolveExecutable("ffmpeg", nil); err != nil || got != tools["ffmpeg"] {
		t.Fatalf("resolveExecutable(ffmpeg) = %q, %v; want %q", got, err, tools["ffmpeg"])
	}

	// Second call is idempotent and marks both as already_present.
	out.Reset()
	res2, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionInstallTools,
		Tools: []string{"blender", "ffmpeg"},
	}, &out)
	if err != nil {
		t.Fatalf("second install_tools failed: %v", err)
	}
	already := res2["already_present"].([]string)
	if len(already) != 2 {
		t.Fatalf("expected 2 already_present tools on re-run, got %#v", res2)
	}
}

func TestToolInstallerTarGzLinuxAndChecksumRejection(t *testing.T) {
	tarGz, tarSHA := buildTestTarGz(t, map[string]string{
		"blender-4.2.23-linux-x64/blender": "#!/bin/sh\necho ok\n",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tarGz)
	}))
	defer srv.Close()

	// Wrong checksum must be rejected before extraction.
	bad := &ToolInstaller{
		Root:                t.TempDir(),
		HTTPClient:          srv.Client(),
		BlenderDownloadBase: srv.URL + "/",
		GOOS:                "linux",
		GOARCH:              "amd64",
		OverrideArchives: map[string]pinnedArchive{
			"blender:linux/amd64": {
				version:  BlenderVersion,
				filename: "blender-4.2.23-linux-x64.tar.gz",
				sha256:   strings.Repeat("0", 64),
			},
		},
	}
	if _, err := bad.Install(context.Background(), "blender", nil); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}

	// Correct checksum succeeds and marks executable ready.
	good := &ToolInstaller{
		Root:                t.TempDir(),
		HTTPClient:          srv.Client(),
		BlenderDownloadBase: srv.URL + "/",
		GOOS:                "linux",
		GOARCH:              "amd64",
		OverrideArchives: map[string]pinnedArchive{
			"blender:linux/amd64": {
				version:  BlenderVersion,
				filename: "blender-4.2.23-linux-x64.tar.gz",
				sha256:   tarSHA,
			},
		},
	}
	exe, err := good.Install(context.Background(), "blender", nil)
	if err != nil {
		t.Fatalf("linux tar.gz install failed: %v", err)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("installed executable missing: %v", err)
	}
}

func TestExtractZipRejectsZipSlip(t *testing.T) {
	evilZip, _ := buildTestZip(t, map[string]string{
		"../../escape.txt": "pwned",
	})
	archivePath := filepath.Join(t.TempDir(), "evil.zip")
	if err := os.WriteFile(archivePath, evilZip, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractZipSafe(archivePath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unsafe archive entry") {
		t.Fatalf("expected zip-slip rejection, got %v", err)
	}
}

func TestProvisionInstallToolsRejectsDisallowedTool(t *testing.T) {
	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	n.EnableTools(t.TempDir())
	if _, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionInstallTools,
		Tools: []string{"bash"},
	}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "cannot be installed remotely") {
		t.Fatalf("expected allowlist rejection on native runner, got %v", err)
	}

	d := NewDocker(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, "docker")
	if _, err := d.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionInstallTools,
		Tools: []string{"bash"},
	}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "no mapped workload image") {
		t.Fatalf("expected allowlist rejection on docker runner, got %v", err)
	}
}

func TestToolInstallerLlamaCppWithCompanionRuntime(t *testing.T) {
	mainZip, mainSHA := buildTestZip(t, map[string]string{
		"bin/llama-server.exe": "fake-llama-server",
	})
	cudartZip, cudartSHA := buildTestZip(t, map[string]string{
		"cudart64_12.dll": "fake-cudart-dll",
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/llama/llama-b13800-bin-win-cuda-12.4-x64.zip":
			_, _ = w.Write(mainZip)
		case "/llama/cudart-llama-bin-win-cuda-12.4-x64.zip":
			_, _ = w.Write(cudartZip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	workDir := t.TempDir()
	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	n.LookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	n.EnableTools(workDir)
	n.ToolInstaller = &ToolInstaller{
		Root:                 n.ToolsDir,
		HTTPClient:           srv.Client(),
		LlamaCppDownloadBase: srv.URL + "/llama/",
		GOOS:                 "windows",
		GOARCH:               "amd64",
		OverrideArchives: map[string]pinnedArchive{
			"llama-cpp:windows/amd64": {
				version:  LlamaCppVersion,
				filename: "llama-b13800-bin-win-cuda-12.4-x64.zip",
				sha256:   mainSHA,
				companions: []pinnedArchive{
					{
						version:  LlamaCppVersion,
						filename: "cudart-llama-bin-win-cuda-12.4-x64.zip",
						sha256:   cudartSHA,
					},
				},
			},
		},
	}

	var out bytes.Buffer
	res, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionInstallTools,
		Tools: []string{"llama-cpp"},
	}, &out)
	if err != nil {
		t.Fatalf("install_tools llama-cpp failed: %v\n%s", err, out.String())
	}
	exe := res["tools"].(map[string]string)["llama-cpp"]
	if !strings.HasSuffix(exe, "llama-server.exe") {
		t.Fatalf("unexpected llama-cpp exe: %q", exe)
	}
	// Companion cudart DLL must sit right beside llama-server.exe
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "cudart64_12.dll")); err != nil {
		t.Fatalf("companion cudart64_12.dll not extracted next to llama-server.exe: %v", err)
	}
	// Both "llama-cpp" and "llama-server" resolve immediately
	if got, err := n.resolveExecutable("llama-server", nil); err != nil || got != exe {
		t.Fatalf("resolveExecutable(llama-server) = %q, %v; want %q", got, err, exe)
	}
}

func TestToolInstallerColmapAndResolveSpec(t *testing.T) {
	colmapZip, colmapSHA := buildTestZip(t, map[string]string{
		"bin/colmap.exe": "fake-colmap-cuda",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/colmap/colmap-x64-windows-cuda.zip" {
			_, _ = w.Write(colmapZip)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	workDir := t.TempDir()
	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	n.LookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	n.EnableTools(workDir)
	n.ToolInstaller = &ToolInstaller{
		Root:               n.ToolsDir,
		HTTPClient:         srv.Client(),
		ColmapDownloadBase: srv.URL + "/colmap/",
		GOOS:               "windows",
		GOARCH:             "amd64",
		OverrideArchives: map[string]pinnedArchive{
			"colmap:windows/amd64": {
				version:  ColmapVersion,
				filename: "colmap-x64-windows-cuda.zip",
				sha256:   colmapSHA,
			},
		},
	}

	var out bytes.Buffer
	res, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionInstallTools,
		Tools: []string{"colmap"},
	}, &out)
	if err != nil {
		t.Fatalf("install_tools colmap failed: %v\n%s", err, out.String())
	}
	exe := res["tools"].(map[string]string)["colmap"]
	if !strings.HasSuffix(exe, "colmap.exe") {
		t.Fatalf("unexpected colmap exe: %q", exe)
	}
	if got, err := n.resolveExecutable("colmap", nil); err != nil || got != exe {
		t.Fatalf("resolveExecutable(colmap) = %q, %v; want %q", got, err, exe)
	}

	// Verify default resolveSpec for colmap (supported windows/amd64 + unsupported linux/arm64)
	plain := &ToolInstaller{Root: workDir}
	if url, spec, err := plain.resolveSpec(context.Background(), "colmap", "windows", "amd64"); err != nil || !strings.Contains(url, ColmapVersion) || spec.filename == "" {
		t.Fatalf("resolveSpec(colmap windows/amd64) = %q, %+v, %v", url, spec, err)
	}
	if _, _, err := plain.resolveSpec(context.Background(), "colmap", "linux", "arm64"); err == nil {
		t.Fatal("expected error for colmap on linux/arm64")
	}
	if _, _, err := plain.resolveSpec(context.Background(), "blender", "linux", "arm64"); err == nil {
		t.Fatal("expected error for blender on linux/arm64")
	}
	if _, _, err := plain.resolveSpec(context.Background(), "llama-cpp", "linux", "arm64"); err == nil {
		t.Fatal("expected error for llama-cpp on linux/arm64")
	}
	if _, _, err := plain.resolveSpec(context.Background(), "unknown", "linux", "amd64"); err == nil {
		t.Fatal("expected error for unknown tool")
	}
}
