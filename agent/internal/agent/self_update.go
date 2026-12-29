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
	// UpgradeRestartExitCode signals a supervisor (xgpu-desktop / systemd) to immediately restart
	// the freshly upgraded xgpu-agent binary.
	UpgradeRestartExitCode = 42
	maxAgentBinaryBytes    = 256 << 20 // 256 MiB ceiling
)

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
	fmt.Fprintf(out, "xgpu-agent: installed %s -> %s (restarting)\n", resolvedTag, exePath)

	return map[string]any{
		"previous_version": currentVersion,
		"target_version":   resolvedTag,
		"asset":            assetName,
		"sha256":           gotSHA,
		"binary_path":      exePath,
		"restarting":       true,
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
