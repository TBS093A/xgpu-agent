package runner

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
)

// CoreWorkloadImages are the GHCR images required by all standard xgpu workloads in Docker mode.
// Matches xgpu-backend config.py defaults.
const (
	CoreInferenceImage   = "ghcr.io/tbs093a/xgpu-inference:4"
	CoreBlenderImage     = "ghcr.io/tbs093a/xgpu-blender:4.2.23"
	CoreFFmpegImage      = "ghcr.io/tbs093a/xgpu-ffmpeg:6.1"
	CoreLlamaCppImage    = "ghcr.io/ggml-org/llama.cpp:server-cuda"
	CoreGLTFPreviewImage = "ghcr.io/tbs093a/xgpu-gltf-preview:0.1.0"
)

var CoreWorkloadImages = []string{
	CoreInferenceImage,
	CoreBlenderImage,
	CoreFFmpegImage,
	CoreGLTFPreviewImage,
}

// WorkloadImageForTool maps an installable tool name to its Docker workload container image.
func WorkloadImageForTool(tool string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "blender":
		return CoreBlenderImage, true
	case "ffmpeg":
		return CoreFFmpegImage, true
	case "llama-cpp":
		return CoreLlamaCppImage, true
	default:
		return "", false
	}
}

// OptionalWorkloadImages are additional images for photogrammetry and CI-runner workloads.
var OptionalWorkloadImages = []string{
	"colmap/colmap:3.11",
	"ghcr.io/nerfstudio-project/nerfstudio:1.1.5",
	"ghcr.io/actions/actions-runner:2.321.0",
}

// NativeOptionalTools are host binaries used by 3D/media workloads in native mode.
var NativeOptionalTools = []string{"blender", "ffmpeg", "gltf-preview"}

// BootstrapOptions configures one-shot local dependency installation (`xgpu-agent bootstrap`).
type BootstrapOptions struct {
	RunnerMode    string // "native" or "docker"
	PythonVersion string // empty -> pyenv.DefaultPythonVersion
	AllImages     bool   // docker only: also pull OptionalWorkloadImages
}

// Bootstrap pre-installs all workload dependencies for the chosen runner mode via the runner's
// Provisioner interface, keeping installer and remote provisioning behavior 100% DRY.
func Bootstrap(ctx context.Context, provisioner Provisioner, opts BootstrapOptions, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	mode := strings.ToLower(strings.TrimSpace(opts.RunnerMode))
	switch mode {
	case "native":
		rt := pyenv.DefaultAIRuntime(opts.PythonVersion)
		fmt.Fprintf(out, "xgpu-agent bootstrap: installing native AI Python %s runtime (torch %s + %d packages)\n",
			rt.Version, rt.Torch, len(rt.Packages))
		res, err := provisioner.Provision(ctx, ProvisionRequest{
			Kind:   ProvisionPythonRuntime,
			Python: &rt,
		}, out)
		if err != nil {
			return fmt.Errorf("native python runtime bootstrap failed: %w", err)
		}
		fmt.Fprintf(out, "xgpu-agent bootstrap: python runtime ready (%v)\n", res["interpreter"])
		if _, err := provisioner.Provision(ctx, ProvisionRequest{
			Kind:  ProvisionVerifyTools,
			Tools: append([]string(nil), NativeOptionalTools...),
		}, out); err != nil {
			fmt.Fprintf(out, "xgpu-agent bootstrap: optional 3D/media tools check: %v (AI workloads are ready)\n", err)
		}
		return nil

	case "docker":
		images := append([]string(nil), CoreWorkloadImages...)
		if opts.AllImages {
			images = append(images, OptionalWorkloadImages...)
		}
		fmt.Fprintf(out, "xgpu-agent bootstrap: pulling %d workload container image(s)\n", len(images))
		for _, img := range images {
			if _, err := provisioner.Provision(ctx, ProvisionRequest{
				Kind:  ProvisionDockerImage,
				Image: img,
			}, out); err != nil {
				return fmt.Errorf("docker image %s bootstrap failed: %w", img, err)
			}
		}
		fmt.Fprintln(out, "xgpu-agent bootstrap: all container workload images are ready")
		return nil

	default:
		return fmt.Errorf("unsupported bootstrap runner mode %q (expected native or docker)", opts.RunnerMode)
	}
}
