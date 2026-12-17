package runner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
)

func TestNativeProvisionVerifyTools(t *testing.T) {
	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, map[string]string{"blender": "/usr/local/bin/blender"})
	n.LookPath = func(file string) (string, error) {
		if file == "ffmpeg" {
			return "/usr/bin/ffmpeg", nil
		}
		return "", errors.New("not found")
	}

	var out bytes.Buffer
	res, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionVerifyTools,
		Tools: []string{"blender", "ffmpeg"},
	}, &out)
	if err != nil {
		t.Fatalf("expected tools to verify, got %v", err)
	}
	tools := res["tools"].(map[string]string)
	if tools["blender"] != "/usr/local/bin/blender" || tools["ffmpeg"] != "/usr/bin/ffmpeg" {
		t.Fatalf("unexpected tools map: %#v", tools)
	}

	out.Reset()
	res, err = n.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionVerifyTools,
		Tools: []string{"ffmpeg", "missing-tool"},
	}, &out)
	if err == nil || !strings.Contains(err.Error(), "missing-tool") {
		t.Fatalf("expected missing tool error, got res=%#v err=%v", res, err)
	}
}

func TestNativeProvisionPythonRuntimeReadyCache(t *testing.T) {
	root := t.TempDir()
	mgr := &pyenv.Manager{Root: root, TorchBackend: "cpu"}
	rt := pyenv.Runtime{Version: "3.11", Torch: "2.5.1", Packages: []string{"transformers==4.46.3"}}
	key := mgr.Key(rt)
	venvDir := filepath.Join(root, "envs", key)
	if err := os.MkdirAll(venvDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venvDir, ".xgpu-ready"), []byte("{}"), 0o640); err != nil {
		t.Fatal(err)
	}

	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	n.Python = mgr

	var out bytes.Buffer
	res, err := n.Provision(context.Background(), ProvisionRequest{
		Kind:   ProvisionPythonRuntime,
		Python: &rt,
	}, &out)
	if err != nil {
		t.Fatalf("expected cached python runtime to succeed, got %v", err)
	}
	if res["venv_key"] != key || res["interpreter"] != pyenv.Interpreter(venvDir) {
		t.Fatalf("unexpected result: %#v", res)
	}
}

func TestDockerProvisionRejectsBadImageRef(t *testing.T) {
	d := NewDocker(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, "docker")
	var out bytes.Buffer
	if _, err := d.Provision(context.Background(), ProvisionRequest{
		Kind:  ProvisionDockerImage,
		Image: "--evil-flag",
	}, &out); err == nil {
		t.Fatal("expected invalid image ref to be rejected")
	}
}
