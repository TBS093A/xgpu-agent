package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultAgentReleasesAPI is the GitHub Releases API root for official xgpu-agent binaries.
	DefaultAgentReleasesAPI = "https://api.github.com/repos/TBS093A/xgpu-agent/releases"
	// DefaultDesktopReleasesAPI is the GitHub Releases API root for official XGPU Desktop installers.
	DefaultDesktopReleasesAPI = "https://api.github.com/repos/TBS093A/xgpu-desktop/releases"
	// UpgradeRestartExitCode signals a supervisor (xgpu-desktop / systemd) to immediately restart
	// the freshly upgraded xgpu-agent binary.
	UpgradeRestartExitCode = 42
	// DesktopUpgradeExitCode signals xgpu-desktop to launch the SHA-256-verified desktop installer
	// recorded in XGPU_DESKTOP_UPDATE_REQUEST silently and relaunch itself.
	DesktopUpgradeExitCode = 43
	maxAgentBinaryBytes    = 256 << 20 // 256 MiB ceiling
)

// ReleaseMarkerPath returns the sibling ".release" file path that xgpu-desktop reads to display
// the installed xgpu-agent release tag (e.g. ".../xgpu-agent.exe" -> ".../xgpu-agent.release").
func ReleaseMarkerPath(exePath string) string {
	ext := filepath.Ext(exePath)
	return strings.TrimSuffix(exePath, ext) + ".release"
}

var validReleaseTagRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type ghReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type ghRelease struct {
	TagName string           `json:"tag_name"`
	Assets  []ghReleaseAsset `json:"assets"`
}

// SelfUpdater downloads, SHA-256-verifies, and atomically replaces the running xgpu-agent binary.
type SelfUpdater struct {
	ReleasesAPI    string
	HTTPClient     *http.Client
	ExecutablePath string
	GOOS           string
	GOARCH         string
}

func (u *SelfUpdater) client() *http.Client {
	if u.HTTPClient != nil {
		return u.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (u *SelfUpdater) apiBase() string {
	if strings.TrimSpace(u.ReleasesAPI) != "" {
		return strings.TrimRight(u.ReleasesAPI, "/")
	}
	return DefaultAgentReleasesAPI
}

func (u *SelfUpdater) platform() (string, string) {
	goos, goarch := u.GOOS, u.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

// ExpectedAgentAssetName returns the canonical GitHub release filename for (goos, goarch).
func ExpectedAgentAssetName(goos, goarch string) (string, error) {
	if goos != "linux" && goos != "windows" {
		return "", fmt.Errorf("self-update is not supported on OS %q", goos)
	}
	if goarch != "amd64" && goarch != "arm64" {
		return "", fmt.Errorf("self-update is not supported on arch %q", goarch)
	}
	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	return fmt.Sprintf("xgpu-agent-%s-%s%s", goos, goarch, ext), nil
}

// Upgrade downloads and installs targetVersion ("latest" or e.g. "v0.19.0") over ExecutablePath.
func (u *SelfUpdater) Upgrade(ctx context.Context, currentVersion, targetVersion string, out io.Writer) (map[string]any, error) {
	if out == nil {
		out = io.Discard
	}
	goos, goarch := u.platform()
	assetName, err := ExpectedAgentAssetName(goos, goarch)
	if err != nil {
		return nil, err
	}
	exePath := strings.TrimSpace(u.ExecutablePath)
	if exePath == "" {
		exePath, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("locate current executable: %w", err)
		}
		if resolved, evalErr := filepath.EvalSymlinks(exePath); evalErr == nil {
			exePath = resolved
		}
	}

	tag := strings.TrimSpace(targetVersion)
	releaseURL := u.apiBase() + "/latest"
	if tag != "" && !strings.EqualFold(tag, "latest") {
		if !validReleaseTagRe.MatchString(tag) {
			return nil, fmt.Errorf("invalid target release version %q", targetVersion)
		}
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
		releaseURL = u.apiBase() + "/tags/" + tag
	}

	fmt.Fprintf(out, "xgpu-agent: checking release metadata (%s)\n", releaseURL)
	rel, err := u.fetchRelease(ctx, releaseURL)
	if err != nil {
		return nil, err
	}
	resolvedTag := strings.TrimSpace(rel.TagName)
	if resolvedTag == "" {
		return nil, errors.New("release metadata missing tag_name")
	}

	var binURL, shaURL string
	shaName := assetName + ".sha256"
	for _, asset := range rel.Assets {
		switch asset.Name {
		case assetName:
			binURL = asset.BrowserDownloadURL
		case shaName:
			shaURL = asset.BrowserDownloadURL
		}
	}
	if binURL == "" {
		return nil, fmt.Errorf("release %s does not contain asset %s", resolvedTag, assetName)
	}
	if shaURL == "" {
		return nil, fmt.Errorf("release %s does not contain checksum %s (refusing unverified binary)", resolvedTag, shaName)
	}

	expectedSHA, err := u.fetchSHA256(ctx, shaURL)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "xgpu-agent: downloading %s (%s)\n", assetName, resolvedTag)

	dir := filepath.Dir(exePath)
	tmpFile, err := os.CreateTemp(dir, ".xgpu-agent-upgrade-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create staging binary in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	gotSHA, nBytes, err := u.downloadToWriter(ctx, binURL, tmpFile)
	closeErr := tmpFile.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return nil, fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", assetName, expectedSHA, gotSHA)
	}
	fmt.Fprintf(out, "xgpu-agent: verified SHA-256 %s... (%d bytes)\n", gotSHA[:16], nBytes)

	if goos != "windows" {
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			return nil, fmt.Errorf("chmod upgraded binary: %w", err)
		}
	}
	if err := swapExecutable(exePath, tmpPath, goos); err != nil {
		return nil, err
	}
	cleanupTmp = false
	markerPath := ReleaseMarkerPath(exePath)
	if markerErr := os.WriteFile(markerPath, []byte(resolvedTag+"\n"), 0o644); markerErr != nil {
		fmt.Fprintf(out, "xgpu-agent: warning: could not update release marker %s: %v\n", markerPath, markerErr)
	}
	fmt.Fprintf(out, "xgpu-agent: installed %s -> %s (restarting)\n", resolvedTag, exePath)

	return map[string]any{
		"previous_version": currentVersion,
		"target_version":   resolvedTag,
		"asset":            assetName,
		"sha256":           gotSHA,
		"binary_path":      exePath,
		"release_marker":   markerPath,
		"restarting":       true,
	}, nil
}

// DesktopUpdateRequest is written to XGPU_DESKTOP_UPDATE_REQUEST so xgpu-desktop can verify
// and launch the downloaded installer silently when xgpu-agent exits with DesktopUpgradeExitCode.
type DesktopUpdateRequest struct {
	Tag           string `json:"tag"`
	InstallerPath string `json:"installer_path"`
	SHA256        string `json:"sha256"`
	Silent        bool   `json:"silent"`
}

// DesktopUpdater downloads and SHA-256-verifies XGPU Desktop installers from GitHub Releases.
type DesktopUpdater struct {
	ReleasesAPI string
	HTTPClient  *http.Client
	UpdatesDir  string
	RequestFile string
	GOOS        string
	GOARCH      string
}

func (d *DesktopUpdater) client() *http.Client {
	if d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (d *DesktopUpdater) apiBase() string {
	if strings.TrimSpace(d.ReleasesAPI) != "" {
		return strings.TrimRight(d.ReleasesAPI, "/")
	}
	return DefaultDesktopReleasesAPI
}

func (d *DesktopUpdater) platform() (string, string) {
	goos, goarch := d.GOOS, d.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

func (d *DesktopUpdater) updatesRoot() (string, error) {
	if strings.TrimSpace(d.UpdatesDir) != "" {
		return d.UpdatesDir, nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		cfgDir = os.TempDir()
	}
	return filepath.Join(cfgDir, "xgpu-desktop", "updates"), nil
}

// SelectDesktopAsset picks the installer asset matching (goos, goarch) from a GitHub Release.
func SelectDesktopAsset(assets []ghReleaseAsset, goos, goarch string) (ghReleaseAsset, error) {
	switch goos {
	case "windows":
		for _, a := range assets {
			if strings.HasSuffix(a.Name, "-setup.exe") && !strings.HasSuffix(a.Name, ".sha256") {
				return a, nil
			}
		}
		for _, a := range assets {
			if strings.HasSuffix(a.Name, ".exe") && !strings.HasSuffix(a.Name, ".sha256") {
				return a, nil
			}
		}
		return ghReleaseAsset{}, errors.New("release does not contain a Windows .exe installer")
	case "linux":
		archHint := "amd64"
		if goarch == "arm64" {
			archHint = "arm64"
		}
		for _, a := range assets {
			if strings.HasSuffix(a.Name, ".deb") && strings.Contains(a.Name, archHint) && !strings.HasSuffix(a.Name, ".sha256") {
				return a, nil
			}
		}
		for _, a := range assets {
			if strings.HasSuffix(a.Name, ".deb") && !strings.HasSuffix(a.Name, ".sha256") {
				return a, nil
			}
		}
		return ghReleaseAsset{}, errors.New("release does not contain a Linux .deb installer")
	default:
		return ghReleaseAsset{}, fmt.Errorf("desktop self-update is not supported on OS %q", goos)
	}
}

// ResolveDesktopInstallerPath returns a sanitized per-tag path under updatesRoot.
func ResolveDesktopInstallerPath(updatesRoot, tag, assetName string) (string, error) {
	base := filepath.Base(strings.ReplaceAll(assetName, "\\", "/"))
	if base == "" || base == "." || base == "/" || base == ".." {
		return "", fmt.Errorf("invalid desktop installer filename %q", assetName)
	}
	var safeTag strings.Builder
	for _, r := range tag {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			safeTag.WriteRune(r)
		} else {
			safeTag.WriteByte('_')
		}
	}
	tagDir := strings.Trim(safeTag.String(), "_")
	if tagDir == "" {
		tagDir = "latest"
	}
	return filepath.Join(updatesRoot, tagDir, base), nil
}

// Upgrade downloads and SHA-256-verifies targetVersion of XGPU Desktop and prepares silent installation.
func (d *DesktopUpdater) Upgrade(ctx context.Context, currentVersion, targetVersion string, out io.Writer) (map[string]any, error) {
	if out == nil {
		out = io.Discard
	}
	goos, goarch := d.platform()
	tag := strings.TrimSpace(targetVersion)
	releaseURL := d.apiBase() + "/latest"
	if tag != "" && !strings.EqualFold(tag, "latest") {
		if !validReleaseTagRe.MatchString(tag) {
			return nil, fmt.Errorf("invalid target desktop release version %q", targetVersion)
		}
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
		releaseURL = d.apiBase() + "/tags/" + tag
	}

	helper := &SelfUpdater{HTTPClient: d.client()}
	fmt.Fprintf(out, "xgpu-agent: checking XGPU Desktop release metadata (%s)\n", releaseURL)
	rel, err := helper.fetchRelease(ctx, releaseURL)
	if err != nil {
		return nil, err
	}
	resolvedTag := strings.TrimSpace(rel.TagName)
	if resolvedTag == "" {
		return nil, errors.New("desktop release metadata missing tag_name")
	}
	asset, err := SelectDesktopAsset(rel.Assets, goos, goarch)
	if err != nil {
		return nil, fmt.Errorf("desktop release %s: %w", resolvedTag, err)
	}
	shaName := asset.Name + ".sha256"
	var shaURL string
	for _, a := range rel.Assets {
		if a.Name == shaName {
			shaURL = a.BrowserDownloadURL
			break
		}
	}
	if shaURL == "" {
		return nil, fmt.Errorf("desktop release %s missing checksum %s (refusing unverified installer)", resolvedTag, shaName)
	}
	expectedSHA, err := helper.fetchSHA256(ctx, shaURL)
	if err != nil {
		return nil, err
	}
	updatesRoot, err := d.updatesRoot()
	if err != nil {
		return nil, err
	}
	destPath, err := ResolveDesktopInstallerPath(updatesRoot, resolvedTag, asset.Name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return nil, fmt.Errorf("create desktop updates dir: %w", err)
	}

	fmt.Fprintf(out, "xgpu-agent: downloading %s (%s)\n", asset.Name, resolvedTag)
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".xgpu-desktop-upgrade-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create staging installer: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	gotSHA, nBytes, err := helper.downloadToWriter(ctx, asset.BrowserDownloadURL, tmpFile)
	closeErr := tmpFile.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return nil, fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", asset.Name, expectedSHA, gotSHA)
	}
	if err := swapExecutable(destPath, tmpPath, goos); err != nil {
		return nil, fmt.Errorf("stage verified desktop installer: %w", err)
	}
	cleanupTmp = false
	fmt.Fprintf(out, "xgpu-agent: verified XGPU Desktop %s SHA-256 %s... (%d bytes)\n", resolvedTag, gotSHA[:16], nBytes)

	reqFile := strings.TrimSpace(d.RequestFile)
	if reqFile == "" {
		reqFile = strings.TrimSpace(os.Getenv("XGPU_DESKTOP_UPDATE_REQUEST"))
	}
	supervised := reqFile != ""
	restarting := false
	mode := "downloaded"
	if supervised {
		if err := os.MkdirAll(filepath.Dir(reqFile), 0o755); err != nil {
			return nil, fmt.Errorf("create desktop signal dir: %w", err)
		}
		payload, err := json.Marshal(DesktopUpdateRequest{
			Tag:           resolvedTag,
			InstallerPath: destPath,
			SHA256:        gotSHA,
			Silent:        true,
		})
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(reqFile, payload, 0o600); err != nil {
			return nil, fmt.Errorf("write desktop update request: %w", err)
		}
		restarting = true
		mode = "supervised"
		fmt.Fprintf(out, "xgpu-agent: handed off verified %s to XGPU Desktop supervisor for silent install\n", resolvedTag)
	} else if goos == "windows" {
		restarting = true
		mode = "detached_windows"
		fmt.Fprintf(out, "xgpu-agent: launching detached silent Windows NSIS upgrade for %s\n", resolvedTag)
	} else {
		fmt.Fprintf(out, "xgpu-agent: verified %s installer saved at %s (install via sudo apt install -y %q)\n", resolvedTag, destPath, destPath)
	}

	return map[string]any{
		"previous_version": currentVersion,
		"target_version":   resolvedTag,
		"asset":            asset.Name,
		"sha256":           gotSHA,
		"installer_path":   destPath,
		"supervised":       supervised,
		"mode":             mode,
		"restarting":       restarting,
	}, nil
}

func swapExecutable(exePath, stagedPath, goos string) error {
	if goos == "windows" {
		backupPath := exePath + ".old"
		_ = os.Remove(backupPath)
		if _, err := os.Stat(exePath); err == nil {
			if err := os.Rename(exePath, backupPath); err != nil {
				return fmt.Errorf("move current binary aside: %w", err)
			}
		}
		if err := os.Rename(stagedPath, exePath); err != nil {
			// Roll back if final rename failed.
			_ = os.Rename(backupPath, exePath)
			return fmt.Errorf("promote upgraded binary: %w", err)
		}
		return nil
	}
	if err := os.Rename(stagedPath, exePath); err != nil {
		return fmt.Errorf("replace binary atomically: %w", err)
	}
	return nil
}

func (u *SelfUpdater) fetchRelease(ctx context.Context, url string) (ghRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ghRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "xgpu-agent-self-updater")
	resp, err := u.client().Do(req)
	if err != nil {
		return ghRelease{}, fmt.Errorf("query release API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ghRelease{}, fmt.Errorf("release API HTTP %d", resp.StatusCode)
	}
	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel); err != nil {
		return ghRelease{}, fmt.Errorf("decode release JSON: %w", err)
	}
	return rel, nil
}

func (u *SelfUpdater) fetchSHA256(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "xgpu-agent-self-updater")
	resp, err := u.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("download checksum: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksum HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return "", errors.New("empty .sha256 file")
	}
	digest := strings.ToLower(strings.TrimSpace(fields[0]))
	if len(digest) != 64 {
		return "", fmt.Errorf("invalid SHA-256 digest length: %q", digest)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", fmt.Errorf("invalid SHA-256 hex: %w", err)
	}
	return digest, nil
}

func (u *SelfUpdater) downloadToWriter(ctx context.Context, url string, dst io.Writer) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "xgpu-agent-self-updater")
	resp, err := u.client().Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("download binary: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("binary download HTTP %d", resp.StatusCode)
	}
	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxAgentBinaryBytes+1)
	n, err := io.Copy(io.MultiWriter(dst, hasher), limited)
	if err != nil {
		return "", n, fmt.Errorf("stream binary: %w", err)
	}
	if n > maxAgentBinaryBytes {
		return "", n, fmt.Errorf("binary exceeds %d MiB limit", maxAgentBinaryBytes>>20)
	}
	return hex.EncodeToString(hasher.Sum(nil)), n, nil
}
