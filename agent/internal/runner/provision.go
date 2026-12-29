package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
)

const (
	ProvisionPythonRuntime = "python_runtime"
	ProvisionDockerImage   = "docker_image"
	ProvisionVerifyTools   = "verify_tools"
	ProvisionInstallTools  = "install_tools"
)

// ProvisionRequest describes a structured, non-shell runtime/package/image provisioning task.
type ProvisionRequest struct {
	Kind   string
	Python *pyenv.Runtime
	Image  string
	Tools  []string
}

// Provisioner is an optional Runner interface allowing the backend to pre-install managed Python
// environments, pull workload container images, or verify native host tools ahead of jobs.
type Provisioner interface {
	Provision(ctx context.Context, req ProvisionRequest, out io.Writer) (map[string]any, error)
}

// Provision executes a structured provisioning directive on a native host runner.
func (n *Native) Provision(ctx context.Context, req ProvisionRequest, out io.Writer) (map[string]any, error) {
	switch req.Kind {
	case ProvisionPythonRuntime:
		if n.Python == nil {
			return nil, errors.New("native runner: managed Python provisioning is not enabled on this node")
		}
		if req.Python == nil || strings.TrimSpace(req.Python.Version) == "" {
			return nil, errors.New("native runner: python_runtime directive requires python.version")
		}
		interp, err := n.Python.Ensure(ctx, *req.Python, out)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"runner":      "native",
			"venv_key":    n.Python.Key(*req.Python),
			"interpreter": interp,
			"backend":     n.Python.TorchBackend,
		}, nil

	case ProvisionVerifyTools:
		if len(req.Tools) == 0 {
			return nil, errors.New("native runner: verify_tools directive requires at least one tool name")
		}
		found := map[string]string{}
		var missing []string
		for _, tool := range req.Tools {
			name := strings.TrimSpace(tool)
			if name == "" {
				continue
			}
			if isPython(name) && n.Python != nil {
				found[name] = "managed-uv-pyenv"
				fmt.Fprintf(out, "xgpu-agent: verified tool %q -> managed uv python environment\n", name)
				continue
			}
			exe, err := n.resolveExecutable(name, nil)
			if err != nil {
				missing = append(missing, name)
				fmt.Fprintf(out, "xgpu-agent: missing tool %q (%v)\n", name, err)
				continue
			}
			found[name] = exe
			fmt.Fprintf(out, "xgpu-agent: verified tool %q -> %s\n", name, exe)
		}
		result := map[string]any{"runner": "native", "tools": found, "missing": missing}
		if len(missing) > 0 {
			return result, fmt.Errorf("missing required tool(s): %s", strings.Join(missing, ", "))
		}
		return result, nil

	case ProvisionInstallTools:
		if len(req.Tools) == 0 {
			return nil, errors.New("native runner: install_tools directive requires at least one tool name")
		}
		installer := n.ToolInstaller
		if installer == nil && strings.TrimSpace(n.ToolsDir) != "" {
			installer = &ToolInstaller{Root: n.ToolsDir}
		}
		resolved := map[string]string{}
		var installed, alreadyPresent []string
		for _, raw := range req.Tools {
			name := strings.ToLower(strings.TrimSpace(raw))
			if name == "" {
				continue
			}
			if !IsInstallableTool(name) {
				return map[string]any{"runner": "native", "tools": resolved},
					fmt.Errorf("tool %q cannot be installed remotely (allowed: blender, ffmpeg, llama-cpp, colmap)", raw)
			}
			if exe, err := n.resolveExecutable(name, nil); err == nil {
				resolved[name] = exe
				alreadyPresent = append(alreadyPresent, name)
				fmt.Fprintf(out, "xgpu-agent: tool %q already installed -> %s\n", name, exe)
				continue
			}
			if installer == nil {
				return map[string]any{"runner": "native", "tools": resolved},
					errors.New("native runner: managed tool installation directory is not configured on this node")
			}
			exe, err := installer.Install(ctx, name, out)
			if err != nil {
				return map[string]any{"runner": "native", "tools": resolved, "installed": installed}, err
			}
			resolved[name] = exe
			installed = append(installed, name)
		}
		return map[string]any{
			"runner":          "native",
			"tools":           resolved,
			"installed":       installed,
			"already_present": alreadyPresent,
		}, nil

	case ProvisionDockerImage:
		return nil, errors.New("native runner cannot pull docker images; send python_runtime, install_tools, or verify_tools instead")

	default:
		return nil, fmt.Errorf("unsupported provision kind %q", req.Kind)
	}
}

// Provision executes a structured provisioning directive on a Docker runner.
func (d *Docker) Provision(ctx context.Context, req ProvisionRequest, out io.Writer) (map[string]any, error) {
	switch req.Kind {
	case ProvisionDockerImage:
		return d.pullImage(ctx, req.Image, out)

	case ProvisionPythonRuntime:
		if strings.TrimSpace(req.Image) != "" {
			return d.pullImage(ctx, req.Image, out)
		}
		fmt.Fprintln(out, "xgpu-agent: docker runner uses container images; skipping native uv venv provisioning")
		return map[string]any{"runner": "docker", "skipped": true}, nil

	case ProvisionInstallTools:
		if len(req.Tools) == 0 {
			return nil, errors.New("docker runner: install_tools directive requires at least one tool name")
		}
		pulled := map[string]string{}
		for _, raw := range req.Tools {
			name := strings.ToLower(strings.TrimSpace(raw))
			if name == "" {
				continue
			}
			img, ok := WorkloadImageForTool(name)
			if !ok {
				return map[string]any{"runner": "docker", "images": pulled},
					fmt.Errorf("tool %q has no mapped workload image (allowed: blender, ffmpeg, llama-cpp)", raw)
			}
			if _, err := d.pullImage(ctx, img, out); err != nil {
				return map[string]any{"runner": "docker", "images": pulled}, err
			}
			pulled[name] = img
		}
		return map[string]any{"runner": "docker", "images": pulled}, nil

	case ProvisionVerifyTools:
		fmt.Fprintln(out, "xgpu-agent: docker runner runs tools inside workload images; verifying docker CLI")
		cmd := exec.CommandContext(ctx, d.Binary, "version", "--format", "{{.Server.Version}}")
		cmd.Stdout = out
		cmd.Stderr = out
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("docker verify failed: %w", err)
		}
		return map[string]any{"runner": "docker", "verified": true}, nil

	default:
		return nil, fmt.Errorf("unsupported provision kind %q", req.Kind)
	}
}

func (d *Docker) pullImage(ctx context.Context, image string, out io.Writer) (map[string]any, error) {
	ref := strings.TrimSpace(image)
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\r\n") {
		return nil, fmt.Errorf("invalid docker image reference %q", image)
	}
	fmt.Fprintf(out, "xgpu-agent: pulling image %s\n", ref)
	cmd := exec.CommandContext(ctx, d.Binary, "pull", ref)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker pull %s: %w", ref, err)
	}
	return map[string]any{"runner": "docker", "image": ref}, nil
}
