package runner

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// BlenderVersion is the pinned Blender LTS release installed by remote provisioning.
	// Matches ghcr.io/tbs093a/xgpu-blender:4.2.23 so native and Docker nodes share the same API.
	BlenderVersion = "4.2.23"

	// DefaultBlenderDownloadBase is the official Blender Foundation 4.2 LTS mirror.
	DefaultBlenderDownloadBase = "https://download.blender.org/release/Blender4.2/"

	// DefaultFFmpegDownloadBase is the official BtbN static GPL FFmpeg builds release (includes NVENC + libx264/x265).
	DefaultFFmpegDownloadBase = "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/"

	// LlamaCppVersion is the pinned ggml-org/llama.cpp release installed by remote provisioning.
	LlamaCppVersion = "b13800"

	// DefaultLlamaCppDownloadBase is the official ggml-org/llama.cpp CUDA binary release.
	DefaultLlamaCppDownloadBase = "https://github.com/ggml-org/llama.cpp/releases/download/" + LlamaCppVersion + "/"

	// ColmapVersion is the pinned COLMAP release installed by remote provisioning for photogrammetry.
	ColmapVersion = "4.2.1"

	// DefaultColmapDownloadBase is the official colmap/colmap GitHub release mirror.
	DefaultColmapDownloadBase = "https://github.com/colmap/colmap/releases/download/" + ColmapVersion + "/"

	toolReadyMarker      = ".xgpu-ready"
	maxToolArchiveBytes  = 2 << 30 // 2 GiB hard ceiling on downloaded archives
	downloadProgressStep = 25 << 20
)

type pinnedArchive struct {
	version    string
	filename   string
	sha256     string
	companions []pinnedArchive
}

// llamaCppArchives pins official ggml-org/llama.cpp b13800 CUDA server archives + companion CUDA runtime libs.
var llamaCppArchives = map[string]pinnedArchive{
	"windows/amd64": {
		version:  LlamaCppVersion,
		filename: "llama-b13800-bin-win-cuda-12.4-x64.zip",
		sha256:   "3f5884ac5e8ccfa069a3cac508a778cc1092ba14b6c00d972c48cb31cbcf2db5",
		companions: []pinnedArchive{
			{
				version:  LlamaCppVersion,
				filename: "cudart-llama-bin-win-cuda-12.4-x64.zip",
				sha256:   "8c79a9b226de4b3cacfd1f83d24f962d0773be79f1e7b75c6af4ded7e32ae1d6",
			},
		},
	},
	"linux/amd64": {
		version:  LlamaCppVersion,
		filename: "llama-b13800-bin-ubuntu-cuda-12.8-x64.tar.gz",
		sha256:   "060ff9fad4f390588d9232588b66b35c858478b86f38256c15d90f2bf42d8b93",
		companions: []pinnedArchive{
			{
				version:  LlamaCppVersion,
				filename: "cudart-llama-b13800-bin-ubuntu-cuda-12.8-x64.tar.gz",
				sha256:   "ff2d78af1c967f6d56c54c510f2bea8fd88878b6b03900cd94084eabde7f7ce7",
			},
		},
	},
}

// blenderArchives pins official Blender 4.2.23 LTS archives by SHA-256 (from blender-4.2.23.sha256).
var blenderArchives = map[string]pinnedArchive{
	"windows/amd64": {
		version:  BlenderVersion,
		filename: "blender-4.2.23-windows-x64.zip",
		sha256:   "82e791475779a7342424a480bdde9a20b43710da9264c60346125aa16cd910cb",
	},
	"linux/amd64": {
		version:  BlenderVersion,
		filename: "blender-4.2.23-linux-x64.tar.xz",
		sha256:   "bea0eb3146be13eae6225409a117b215184f41b7f79e799f97cb3abb8f6dc404",
	},
}

// ffmpegCandidates lists preferred static GPL archive filenames in BtbN's checksums.sha256 per platform.
// Stable n8.1 branch is preferred, with automatic fallback to master if a future release supersedes 8.1.
var ffmpegCandidates = map[string][]string{
	"windows/amd64": {"ffmpeg-n8.1-latest-win64-gpl-8.1.zip", "ffmpeg-master-latest-win64-gpl.zip"},
	"windows/arm64": {"ffmpeg-n8.1-latest-winarm64-gpl-8.1.zip", "ffmpeg-master-latest-winarm64-gpl.zip"},
	"linux/amd64":   {"ffmpeg-n8.1-latest-linux64-gpl-8.1.tar.xz", "ffmpeg-master-latest-linux64-gpl.tar.xz"},
	"linux/arm64":   {"ffmpeg-n8.1-latest-linuxarm64-gpl-8.1.tar.xz", "ffmpeg-master-latest-linuxarm64-gpl.tar.xz"},
}

// colmapArchives pins official colmap/colmap 4.2.1 CUDA archives by SHA-256.
var colmapArchives = map[string]pinnedArchive{
	"windows/amd64": {
		version:  ColmapVersion,
		filename: "colmap-x64-windows-cuda.zip",
		sha256:   "e9c5cbd84c2ea986d2e970a2473fc2d2e6b34a2cdcf5d3df2765c319a63af881",
	},
}

// IsInstallableTool reports whether tool is on the strict remote-installation allowlist.
func IsInstallableTool(tool string) bool {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "blender", "ffmpeg", "llama-cpp", "colmap":
		return true
	default:
		return false
	}
}

// ToolInstaller downloads, SHA-256-verifies, and atomically installs allowlisted native host tools
// (Blender, FFmpeg, and llama.cpp) under Root without requiring administrator/root privileges or shell execution.
type ToolInstaller struct {
	Root                 string
	HTTPClient           *http.Client
	BlenderDownloadBase  string
	FFmpegDownloadBase   string
	LlamaCppDownloadBase string
	ColmapDownloadBase   string
	GOOS                 string
	GOARCH               string
	// OverrideArchives allows tests to substitute local archive definitions without changing package globals.
	OverrideArchives map[string]pinnedArchive

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (t *ToolInstaller) toolLock(name string) *sync.Mutex {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.locks == nil {
		t.locks = map[string]*sync.Mutex{}
	}
	lk, ok := t.locks[name]
	if !ok {
		lk = &sync.Mutex{}
		t.locks[name] = lk
	}
	return lk
}

func (t *ToolInstaller) platform() (string, string) {
	goos, goarch := t.GOOS, t.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

func (t *ToolInstaller) client() *http.Client {
	if t.HTTPClient != nil {
		return t.HTTPClient
	}
	return &http.Client{Timeout: 25 * time.Minute}
}

func (t *ToolInstaller) blenderBase() string {
	if strings.TrimSpace(t.BlenderDownloadBase) != "" {
		return strings.TrimRight(t.BlenderDownloadBase, "/") + "/"
	}
	return DefaultBlenderDownloadBase
}

func (t *ToolInstaller) ffmpegBase() string {
	if strings.TrimSpace(t.FFmpegDownloadBase) != "" {
		return strings.TrimRight(t.FFmpegDownloadBase, "/") + "/"
	}
	return DefaultFFmpegDownloadBase
}

func (t *ToolInstaller) llamaCppBase() string {
	if strings.TrimSpace(t.LlamaCppDownloadBase) != "" {
		return strings.TrimRight(t.LlamaCppDownloadBase, "/") + "/"
	}
	return DefaultLlamaCppDownloadBase
}

func (t *ToolInstaller) colmapBase() string {
	if strings.TrimSpace(t.ColmapDownloadBase) != "" {
		return strings.TrimRight(t.ColmapDownloadBase, "/") + "/"
	}
	return DefaultColmapDownloadBase
}

// Install ensures tool ("blender", "ffmpeg", "llama-cpp", or "colmap") is installed under t.Root and returns its executable path.
func (t *ToolInstaller) Install(ctx context.Context, tool string, out io.Writer) (string, error) {
	if out == nil {
		out = io.Discard
	}
	name := strings.ToLower(strings.TrimSpace(tool))
	if !IsInstallableTool(name) {
		return "", fmt.Errorf("tool %q is not in the remote installation allowlist (allowed: blender, ffmpeg, llama-cpp, colmap)", tool)
	}
	if strings.TrimSpace(t.Root) == "" {
		return "", errors.New("tool installer root directory is not configured")
	}

	lk := t.toolLock(name)
	lk.Lock()
	defer lk.Unlock()

	if existing := findManagedTool(t.Root, name); existing != "" {
		fmt.Fprintf(out, "xgpu-agent: managed tool %q already ready -> %s\n", name, existing)
		return existing, nil
	}

	goos, goarch := t.platform()
	downloadURL, spec, err := t.resolveSpec(ctx, name, goos, goarch)
	if err != nil {
		return "", err
	}

	targetDir := filepath.Join(t.Root, name, spec.version)
	if readyExe := readReadyTool(targetDir); readyExe != "" {
		fmt.Fprintf(out, "xgpu-agent: managed tool %q (%s) already ready -> %s\n", name, spec.version, readyExe)
		return readyExe, nil
	}

	fmt.Fprintf(out, "xgpu-agent: installing %s %s for %s/%s\n", name, spec.version, goos, goarch)
	dlDir := filepath.Join(t.Root, ".downloads")
	if err := os.MkdirAll(dlDir, 0o750); err != nil {
		return "", fmt.Errorf("create download dir: %w", err)
	}
	archivePath := filepath.Join(dlDir, fmt.Sprintf("%s-%d-%s", name, time.Now().UnixNano(), filepath.Base(spec.filename)))
	defer os.Remove(archivePath)

	gotHash, err := downloadToFileWithSHA256(ctx, t.client(), downloadURL, archivePath, out)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	if !strings.EqualFold(gotHash, spec.sha256) {
		return "", fmt.Errorf("%s archive checksum mismatch: got %s, want %s", spec.filename, gotHash, spec.sha256)
	}
	fmt.Fprintf(out, "xgpu-agent: verified sha256 %s...\n", gotHash[:min(16, len(gotHash))])

	if err := os.MkdirAll(filepath.Dir(targetDir), 0o750); err != nil {
		return "", fmt.Errorf("create tool parent dir: %w", err)
	}
	stageDir := fmt.Sprintf("%s.staging-%d", targetDir, time.Now().UnixNano())
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	fmt.Fprintf(out, "xgpu-agent: extracting %s\n", spec.filename)
	if err := extractToolArchive(ctx, archivePath, stageDir); err != nil {
		return "", fmt.Errorf("extract %s: %w", spec.filename, err)
	}

	exeName := toolExecutableFilename(name, goos)
	relExe, err := findRelativeExecutable(stageDir, exeName)
	if err != nil {
		return "", fmt.Errorf("installed archive for %s is missing %s: %w", name, exeName, err)
	}
	// Download, SHA-256-verify, and extract any companion runtime libraries (e.g. cudart for llama-cpp)
	// directly beside the installed executable so dynamic library loading works with zero host setup.
	exeDir := filepath.Dir(filepath.Join(stageDir, relExe))
	baseURL := strings.TrimSuffix(downloadURL, spec.filename)
	for _, comp := range spec.companions {
		fmt.Fprintf(out, "xgpu-agent: installing companion runtime %s\n", comp.filename)
		compPath := filepath.Join(dlDir, fmt.Sprintf("%s-comp-%d-%s", name, time.Now().UnixNano(), filepath.Base(comp.filename)))
		compHash, dlErr := downloadToFileWithSHA256(ctx, t.client(), baseURL+comp.filename, compPath, out)
		if dlErr != nil {
			_ = os.Remove(compPath)
			return "", fmt.Errorf("download companion %s: %w", comp.filename, dlErr)
		}
		if !strings.EqualFold(compHash, comp.sha256) {
			_ = os.Remove(compPath)
			return "", fmt.Errorf("%s archive checksum mismatch: got %s, want %s", comp.filename, compHash, comp.sha256)
		}
		fmt.Fprintf(out, "xgpu-agent: verified companion sha256 %s...\n", compHash[:min(16, len(compHash))])
		extErr := extractToolArchive(ctx, compPath, exeDir)
		_ = os.Remove(compPath)
		if extErr != nil {
			return "", fmt.Errorf("extract companion %s: %w", comp.filename, extErr)
		}
	}
	if goos != "windows" {
		_ = os.Chmod(filepath.Join(stageDir, relExe), 0o755)
	}
	if err := os.WriteFile(filepath.Join(stageDir, toolReadyMarker), []byte(filepath.ToSlash(relExe)+"\n"), 0o640); err != nil {
		return "", fmt.Errorf("write ready marker: %w", err)
	}

	_ = os.RemoveAll(targetDir)
	if err := os.Rename(stageDir, targetDir); err != nil {
		return "", fmt.Errorf("finalize %s installation: %w", name, err)
	}

	finalExe := filepath.Join(targetDir, filepath.FromSlash(relExe))
	fmt.Fprintf(out, "xgpu-agent: installed %s -> %s\n", name, finalExe)
	return finalExe, nil
}

func (t *ToolInstaller) resolveSpec(ctx context.Context, name, goos, goarch string) (string, pinnedArchive, error) {
	key := name + ":" + goos + "/" + goarch
	if spec, ok := t.OverrideArchives[key]; ok {
		base := t.blenderBase()
		if name == "ffmpeg" {
			base = t.ffmpegBase()
		} else if name == "llama-cpp" {
			base = t.llamaCppBase()
		} else if name == "colmap" {
			base = t.colmapBase()
		}
		return base + spec.filename, spec, nil
	}

	plat := goos + "/" + goarch
	switch name {
	case "blender":
		spec, ok := blenderArchives[plat]
		if !ok {
			return "", pinnedArchive{}, fmt.Errorf("remote blender installation is not supported on %s (supported: windows/amd64, linux/amd64)", plat)
		}
		return t.blenderBase() + spec.filename, spec, nil

	case "llama-cpp":
		spec, ok := llamaCppArchives[plat]
		if !ok {
			return "", pinnedArchive{}, fmt.Errorf("remote llama-cpp installation is not supported on %s (supported: windows/amd64, linux/amd64)", plat)
		}
		return t.llamaCppBase() + spec.filename, spec, nil

	case "colmap":
		spec, ok := colmapArchives[plat]
		if !ok {
			return "", pinnedArchive{}, fmt.Errorf("remote colmap installation is not supported on %s (supported: windows/amd64; on Linux install system colmap or run Docker mode)", plat)
		}
		return t.colmapBase() + spec.filename, spec, nil

	case "ffmpeg":
		candidates, ok := ffmpegCandidates[plat]
		if !ok {
			return "", pinnedArchive{}, fmt.Errorf("remote ffmpeg installation is not supported on %s (supported: windows/amd64, windows/arm64, linux/amd64, linux/arm64)", plat)
		}
		checksums, err := fetchChecksumsMap(ctx, t.client(), t.ffmpegBase()+"checksums.sha256")
		if err != nil {
			return "", pinnedArchive{}, fmt.Errorf("fetch ffmpeg checksums: %w", err)
		}
		for _, candidate := range candidates {
			if sum, found := checksums[candidate]; found {
				version := "btbn-" + sum[:min(12, len(sum))]
				return t.ffmpegBase() + candidate, pinnedArchive{
					version:  version,
					filename: candidate,
					sha256:   sum,
				}, nil
			}
		}
		return "", pinnedArchive{}, fmt.Errorf("no matching ffmpeg build found in checksums.sha256 for %s", plat)

	default:
		return "", pinnedArchive{}, fmt.Errorf("unsupported tool %q", name)
	}
}

func fetchChecksumsMap(ctx context.Context, client *http.Client, url string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	out := map[string]string{}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 2<<20))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		file := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if len(sum) == 64 && file != "" {
			out[file] = sum
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func downloadToFileWithSHA256(ctx context.Context, client *http.Client, url, destPath string, out io.Writer) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", url, resp.Status)
	}

	f, err := os.Create(destPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxToolArchiveBytes+1)
	buf := make([]byte, 256<<10)
	var total int64
	var nextReport int64 = downloadProgressStep
	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxToolArchiveBytes {
				return "", fmt.Errorf("archive exceeds %d MiB safety limit", maxToolArchiveBytes>>20)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return "", werr
			}
			_, _ = hasher.Write(buf[:n])
			if total >= nextReport {
				if resp.ContentLength > 0 {
					fmt.Fprintf(out, "xgpu-agent: downloaded %d / %d MiB\n", total>>20, resp.ContentLength>>20)
				} else {
					fmt.Fprintf(out, "xgpu-agent: downloaded %d MiB\n", total>>20)
				}
				nextReport += downloadProgressStep
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func extractToolArchive(ctx context.Context, archivePath, destDir string) error {
	lower := strings.ToLower(archivePath)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		return extractZipSafe(archivePath, destDir)
	case strings.HasSuffix(lower, ".tar.gz"), strings.HasSuffix(lower, ".tgz"):
		return extractTarGzSafe(archivePath, destDir)
	case strings.HasSuffix(lower, ".tar.xz"):
		return extractTarXzSafe(ctx, archivePath, destDir)
	default:
		return fmt.Errorf("unsupported archive format %q", filepath.Base(archivePath))
	}
}

func safeArchiveJoin(destDir, rawName string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(rawName))
	if cleaned == "." || cleaned == "" {
		return destDir, nil
	}
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) || cleaned == ".." {
		return "", fmt.Errorf("unsafe archive entry path %q", rawName)
	}
	// Reject Windows drive-letter paths (e.g. C:\foo) even when validating on Unix.
	if len(cleaned) >= 2 && cleaned[1] == ':' {
		return "", fmt.Errorf("unsafe drive-qualified archive entry %q", rawName)
	}
	target := filepath.Join(destDir, cleaned)
	rel, err := filepath.Rel(destDir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry %q escapes destination", rawName)
	}
	return target, nil
}

func extractZipSafe(archivePath, destDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	for _, f := range zr.File {
		target, err := safeArchiveJoin(destDir, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			continue // skip symlinks in zip archives for safety
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		if err := copyZipEntry(f, target); err != nil {
			return err
		}
	}
	return nil
}

func copyZipEntry(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	perm := f.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, rc); err != nil {
		return err
	}
	return out.Close()
}

func extractTarGzSafe(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safeArchiveJoin(destDir, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm == 0 {
				perm = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
}

func extractTarXzSafe(ctx context.Context, archivePath, destDir string) error {
	tarBin, err := exec.LookPath("tar")
	if err != nil {
		return errors.New("tar executable is required to extract .tar.xz archives on this host")
	}
	listCmd := exec.CommandContext(ctx, tarBin, "-tJf", archivePath)
	listing, err := listCmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("inspect tar.xz archive: %w (%s)", err, strings.TrimSpace(string(listing)))
	}
	scanner := bufio.NewScanner(strings.NewReader(string(listing)))
	for scanner.Scan() {
		entry := strings.TrimSpace(scanner.Text())
		if entry == "" {
			continue
		}
		if _, err := safeArchiveJoin(destDir, entry); err != nil {
			return err
		}
	}
	extractCmd := exec.CommandContext(ctx, tarBin, "-xJf", archivePath, "-C", destDir)
	if out, err := extractCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tar -xJf failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func toolExecutableFilename(name, goos string) string {
	stem := name
	if strings.EqualFold(strings.TrimSpace(name), "llama-cpp") {
		stem = "llama-server"
	}
	if goos == "windows" {
		return stem + ".exe"
	}
	return stem
}

func findRelativeExecutable(rootDir, exeName string) (string, error) {
	want := strings.ToLower(exeName)
	var match string
	err := filepath.WalkDir(rootDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if strings.ToLower(d.Name()) == want {
			rel, relErr := filepath.Rel(rootDir, p)
			if relErr == nil {
				if match == "" || len(rel) < len(match) {
					match = rel
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if match == "" {
		return "", fmt.Errorf("file %q not found in extracted archive", exeName)
	}
	return match, nil
}

// findManagedTool returns the absolute path of a ready managed tool under <toolsRoot>/<tool>/*.
func findManagedTool(toolsRoot, tool string) string {
	if strings.TrimSpace(toolsRoot) == "" {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(tool))
	if name == "" {
		return ""
	}
	entries, err := os.ReadDir(filepath.Join(toolsRoot, name))
	if err != nil {
		return ""
	}
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && !strings.Contains(e.Name(), ".staging-") {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i] > dirs[j] })
	for _, dir := range dirs {
		if exe := readReadyTool(filepath.Join(toolsRoot, name, dir)); exe != "" {
			return exe
		}
	}
	return ""
}

func readReadyTool(installDir string) string {
	raw, err := os.ReadFile(filepath.Join(installDir, toolReadyMarker))
	if err != nil {
		return ""
	}
	rel := strings.TrimSpace(string(raw))
	if rel == "" {
		return ""
	}
	full, err := safeArchiveJoin(installDir, rel)
	if err != nil {
		return ""
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		return ""
	}
	return full
}
