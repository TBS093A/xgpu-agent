package runner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
)

type fakeProvisioner struct {
	calls []ProvisionRequest
	fail  func(ProvisionRequest) error
}

func (f *fakeProvisioner) Provision(_ context.Context, req ProvisionRequest, _ io.Writer) (map[string]any, error) {
	f.calls = append(f.calls, req)
	if f.fail != nil {
		if err := f.fail(req); err != nil {
			return nil, err
		}
	}
	if req.Kind == ProvisionPythonRuntime {
		return map[string]any{"interpreter": "/fake/venv/bin/python"}, nil
	}
	return map[string]any{"ok": true}, nil
}

func TestBootstrapNativeInstallsDefaultAIRuntimeAndToleratesMissingOptionalTools(t *testing.T) {
	fp := &fakeProvisioner{
		fail: func(req ProvisionRequest) error {
			if req.Kind == ProvisionVerifyTools {
				return errors.New("missing required tool(s): blender, ffmpeg")
			}
			return nil
		},
	}
	var out bytes.Buffer
	err := Bootstrap(context.Background(), fp, BootstrapOptions{RunnerMode: "native"}, &out)
	if err != nil {
		t.Fatalf("expected native bootstrap to succeed when only optional tools are missing: %v", err)
	}
	if len(fp.calls) != 2 {
		t.Fatalf("expected 2 provision calls (python_runtime + verify_tools), got %d", len(fp.calls))
	}
	pyReq := fp.calls[0]
	if pyReq.Kind != ProvisionPythonRuntime || pyReq.Python == nil {
		t.Fatalf("unexpected first request: %+v", pyReq)
	}
	if pyReq.Python.Version != pyenv.DefaultPythonVersion || pyReq.Python.Torch != pyenv.DefaultTorchVersion {
		t.Fatalf("unexpected runtime version/torch: %+v", pyReq.Python)
	}
	if !slices.Equal(pyReq.Python.Packages, pyenv.DefaultAIPackages) {
		t.Fatalf("packages mismatch: %v", pyReq.Python.Packages)
	}
	if fp.calls[1].Kind != ProvisionVerifyTools || !slices.Equal(fp.calls[1].Tools, NativeOptionalTools) {
		t.Fatalf("unexpected second request: %+v", fp.calls[1])
	}
	if !strings.Contains(out.String(), "AI workloads are ready") {
		t.Fatalf("expected informative optional-tools log, got: %s", out.String())
	}
}

func TestBootstrapNativePropagatesPythonError(t *testing.T) {
	fp := &fakeProvisioner{
		fail: func(req ProvisionRequest) error {
			if req.Kind == ProvisionPythonRuntime {
				return errors.New("uv failed")
			}
			return nil
		},
	}
	err := Bootstrap(context.Background(), fp, BootstrapOptions{RunnerMode: "native", PythonVersion: "3.11"}, nil)
	if err == nil || !strings.Contains(err.Error(), "uv failed") {
		t.Fatalf("expected error propagation, got %v", err)
	}
}

func TestBootstrapDockerPullsCoreAndOptionalImages(t *testing.T) {
	fp := &fakeProvisioner{}
	if err := Bootstrap(context.Background(), fp, BootstrapOptions{RunnerMode: "docker"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("core docker bootstrap failed: %v", err)
	}
	if len(fp.calls) != len(CoreWorkloadImages) {
		t.Fatalf("got %d calls, want %d", len(fp.calls), len(CoreWorkloadImages))
	}
	for i, img := range CoreWorkloadImages {
		if fp.calls[i].Kind != ProvisionDockerImage || fp.calls[i].Image != img {
			t.Fatalf("call %d = %+v, want docker_image %s", i, fp.calls[i], img)
		}
	}

	fpAll := &fakeProvisioner{}
	if err := Bootstrap(context.Background(), fpAll, BootstrapOptions{RunnerMode: "docker", AllImages: true}, &bytes.Buffer{}); err != nil {
		t.Fatalf("all-images docker bootstrap failed: %v", err)
	}
	wantTotal := len(CoreWorkloadImages) + len(OptionalWorkloadImages)
	if len(fpAll.calls) != wantTotal {
		t.Fatalf("got %d calls, want %d", len(fpAll.calls), wantTotal)
	}
}

func TestBootstrapRejectsUnknownRunnerAndPropagatesDockerError(t *testing.T) {
	fp := &fakeProvisioner{}
	if err := Bootstrap(context.Background(), fp, BootstrapOptions{RunnerMode: "k8s"}, nil); err == nil {
		t.Fatal("expected error for unsupported runner mode")
	}
	fpFail := &fakeProvisioner{
		fail: func(ProvisionRequest) error { return errors.New("pull denied") },
	}
	if err := Bootstrap(context.Background(), fpFail, BootstrapOptions{RunnerMode: "docker"}, nil); err == nil || !strings.Contains(err.Error(), "pull denied") {
		t.Fatalf("expected pull error, got %v", err)
	}
}
