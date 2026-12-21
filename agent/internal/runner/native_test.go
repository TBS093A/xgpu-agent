package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
)

func TestNativeRunnerRewritesMountPathsAndRunsProcessDirectly(t *testing.T) {
	workDir := t.TempDir()
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(workDir, "job.py")
	script := `import os, sys
out_path = sys.argv[1]
with open(out_path, "w") as f:
    f.write("cuda=" + os.environ.get("CUDA_VISIBLE_DEVICES", "") + "|data=" + os.environ.get("DATA_DIR", ""))
print("NATIVE_OK")
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	policy := sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096, GPUs: "all"}
	nr := NewNative(policy, nil)
	if nr.ContainerUser() != nil {
		t.Fatalf("expected nil ContainerUser for native runner")
	}

	h, err := nr.Start(context.Background(), sandbox.Spec{
		Name:     "attempt-native-1",
		Command:  []string{"python3", "/work/job.py", "/work/out/result.txt"},
		Env:      map[string]string{"DATA_DIR": "/work/input"},
		Mounts:   []sandbox.Mount{{Host: workDir, Container: "/work"}, {Host: outDir, Container: "/work/out"}},
		GPU:      true,
		GPUUUIDs: []string{"GPU-abc-123"},
		Slots:    1,
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var lines []string
	for line := range h.Lines() {
		lines = append(lines, line)
	}
	if code := h.Wait(); code != 0 {
		t.Fatalf("expected exit 0, got %d (lines=%v)", code, lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "NATIVE_OK") {
		t.Fatalf("expected NATIVE_OK in stdout, got %v", lines)
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "result.txt"))
	if err != nil {
		t.Fatalf("expected output file written via rewritten mount path: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "cuda=GPU-abc-123") {
		t.Fatalf("expected leased GPU UUID in CUDA_VISIBLE_DEVICES, got %q", got)
	}
	if !strings.Contains(got, filepath.Join(workDir, "input")) {
		t.Fatalf("expected rewritten DATA_DIR mount path, got %q", got)
	}
}

func TestNativeRunnerIgnoresTheMicrosoftStorePythonAlias(t *testing.T) {
	nr := NewNative(sandbox.Policy{}, nil)
	nr.LookPath = func(file string) (string, error) {
		if strings.HasPrefix(file, "python") {
			return `C:\Users\me\AppData\Local\Microsoft\WindowsApps\` + file + ".exe", nil
		}
		return "", errors.New("not found")
	}
	_, err := nr.resolveExecutable("python", nil)
	if err == nil || !strings.Contains(err.Error(), "Microsoft Store app alias") {
		t.Fatalf("the Store alias must not count as python, got err=%v", err)
	}

	nr.Tools = map[string]string{"python": `C:\Python312\python.exe`}
	if resolved, err := nr.resolveExecutable("python", nil); err != nil || resolved != `C:\Python312\python.exe` {
		t.Fatalf("an explicit XGPU_NATIVE_TOOLS path still wins, got %q err=%v", resolved, err)
	}
}

func TestNativeRunnerOffersOnlyCapabilitiesWhoseToolResolves(t *testing.T) {
	nr := NewNative(sandbox.Policy{}, map[string]string{"blender": "/opt/blender/blender"})
	nr.LookPath = func(string) (string, error) { return "", errors.New("not found") }

	kept, missing := nr.SupportedCapabilities([]string{"blender-render", "batch-inference", "inference-server", "container-batch"})
	if strings.Join(kept, ",") != "blender-render,container-batch" {
		t.Fatalf("kept %v", kept)
	}
	if len(missing) != 2 || !strings.Contains(missing["batch-inference"], `"python"`) {
		t.Fatalf("missing %v", missing)
	}
}

func TestNativeRunnerResolvesCustomToolOverrideAndRejectsMissingExecutable(t *testing.T) {
	nr := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, map[string]string{
		"blender": "/opt/blender/blender",
	})
	resolved, err := nr.resolveExecutable("blender", nil)
	if err != nil || resolved != "/opt/blender/blender" {
		t.Fatalf("expected custom blender path, got %q err=%v", resolved, err)
	}
	if _, err := nr.resolveExecutable("nonexistent-xgpu-tool-xyz", nil); err == nil {
		t.Fatal("expected error for missing native executable")
	}
}

func TestNativeCapabilitiesDistinguishGltfPreviewAndDiloco(t *testing.T) {
	nr := NewNative(sandbox.Policy{}, map[string]string{
		"blender": "/opt/blender/blender",
		"python":  "/opt/python/bin/python3",
	})
	nr.LookPath = func(string) (string, error) { return "", errors.New("not found") }

	kept, missing := nr.SupportedCapabilities([]string{"blender-render", "gltf-preview", "diloco"})
	if strings.Join(kept, ",") != "blender-render,diloco" {
		t.Fatalf("expected blender-render and diloco kept, got %v (missing=%v)", kept, missing)
	}
	if !strings.Contains(missing["gltf-preview"], `"gltf-preview"`) {
		t.Fatalf("expected gltf-preview to require gltf-preview binary, got %q", missing["gltf-preview"])
	}
}

func TestSummarizeCommandTruncatesLongInlineScripts(t *testing.T) {
	longScript := "import os\n" + strings.Repeat("x = 1\n", 80)
	cases := []struct {
		name      string
		exe       string
		args      []string
		wantSub   string
		rejectSub string
	}{
		{
			name:    "short command untouched",
			exe:     "blender",
			args:    []string{"-b", "/work/in/scene.blend", "-a"},
			wantSub: "blender -b /work/in/scene.blend -a",
		},
		{
			name:      "python -c truncated without newlines",
			exe:       "python",
			args:      []string{"-c", longScript},
			wantSub:   "bytes)",
			rejectSub: "\n",
		},
		{
			name:      "blender --python-expr truncated",
			exe:       "blender",
			args:      []string{"-b", "scene.blend", "--python-expr", longScript},
			wantSub:   "... (",
			rejectSub: "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeCommand(tc.exe, tc.args)
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("summarizeCommand() = %q, want substring %q", got, tc.wantSub)
			}
			if tc.rejectSub != "" && strings.Contains(got, tc.rejectSub) {
				t.Fatalf("summarizeCommand() = %q, must not contain %q", got, tc.rejectSub)
			}
		})
	}
}

func TestNativeRunnerStopWithGraceWritesStopFileAndLetsProcessExitCleanly(t *testing.T) {
	workDir := t.TempDir()
	outDir := filepath.Join(workDir, "out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(workDir, "train.py")
	script := `import os, signal, sys, time
signal.signal(signal.SIGINT, signal.SIG_IGN)
stop_file = os.environ["XGPU_STOP_FILE"]
print("TRAIN_READY", flush=True)
while not os.path.exists(stop_file):
    time.sleep(0.05)
with open(sys.argv[1], "w") as fh:
    fh.write("checkpoint_flushed")
print("CKPT_SAVED", flush=True)
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	nr := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	h, err := nr.Start(context.Background(), sandbox.Spec{
		Name:    "attempt-grace-1",
		Command: []string{"python3", "/work/train.py", "/work/out/saved.txt"},
		Env:     map[string]string{"XGPU_STOP_FILE": "/work/.xgpu-stop"},
		Mounts:  []sandbox.Mount{{Host: workDir, Container: "/work"}, {Host: outDir, Container: "/work/out"}},
		Slots:   1,
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	gs, ok := h.(GracefulStopper)
	if !ok {
		t.Fatal("native handle must implement GracefulStopper")
	}
	ready := make(chan struct{})
	go func() {
		for line := range h.Lines() {
			if line == "TRAIN_READY" {
				close(ready)
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TRAIN_READY")
	}
	gs.StopWithGrace(5 * time.Second)
	if code := h.Wait(); code != 0 {
		t.Fatalf("expected clean exit 0 after stop file, got %d", code)
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "saved.txt"))
	if err != nil || string(raw) != "checkpoint_flushed" {
		t.Fatalf("expected checkpoint_flushed, got %q err=%v", string(raw), err)
	}
}

func TestIsTorchrunAndPrependPathDir(t *testing.T) {
	if !isTorchrun("torchrun") || !isTorchrun(`C:\venv\Scripts\torchrun.exe`) || isTorchrun("python") {
		t.Fatal("unexpected isTorchrun classification")
	}
	env := prependPathDir([]string{"HOME=/tmp", "PATH=/usr/bin"}, "/venv/bin")
	if !strings.Contains(strings.Join(env, "\n"), "PATH=/venv/bin"+string(os.PathListSeparator)+"/usr/bin") {
		t.Fatalf("expected /venv/bin prepended to PATH, got %v", env)
	}
	added := prependPathDir([]string{"HOME=/tmp"}, "/venv/bin")
	if !strings.Contains(strings.Join(added, "\n"), "PATH=/venv/bin") {
		t.Fatalf("expected PATH created when missing, got %v", added)
	}
}

func TestNativeStopKillsSpawnedChildProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell child-tree test")
	}
	n := &Native{StopTimeout: 200 * time.Millisecond}
	handle, err := n.Start(context.Background(), sandbox.Spec{
		Command: []string{"sh", "-c", "sleep 30 & echo ready; wait"},
		Mounts:  []sandbox.Mount{{Host: t.TempDir(), Container: "/work"}},
	})
	if err != nil {
		t.Fatalf("start failed: %v", err)
	}
	// Wait for child to spawn before stopping
	select {
	case line := <-handle.Lines():
		if line != "ready" {
			t.Fatalf("unexpected first line: %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ready line")
	}

	start := time.Now()
	handle.Stop()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Stop hung waiting on orphaned child: %v", elapsed)
	}
}

func TestDiscoverToolInCandidatesPrefersNewestVersion(t *testing.T) {
	root := t.TempDir()
	oldDir := filepath.Join(root, "Blender 4.1")
	newDir := filepath.Join(root, "Blender 4.3")
	for _, dir := range []string{oldDir, newDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blender.exe"), []byte("exe"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := discoverToolInCandidates("blender", []string{filepath.Join(root, "Blender *", "blender.exe")})
	want := filepath.Join(newDir, "blender.exe")
	if got != want {
		t.Fatalf("expected newest blender %q, got %q", want, got)
	}
	globs := defaultToolGlobs("ffmpeg", "windows", func(k string) string {
		if k == "LOCALAPPDATA" {
			return `C:\Users\alice\AppData\Local`
		}
		return ""
	})
	if len(globs) == 0 || !strings.Contains(strings.Join(globs, "\n"), "WinGet") {
		t.Fatalf("expected WinGet discovery globs for windows ffmpeg, got %v", globs)
	}
}
