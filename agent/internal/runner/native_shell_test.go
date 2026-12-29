package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
)

func TestRewriteScriptMounts(t *testing.T) {
	mounts := []sandbox.Mount{
		{Host: "/tmp/work/in", Container: "/work/in"},
		{Host: "/tmp/work/out", Container: "/work/out"},
		{Host: "/tmp/work/tmp", Container: "/work/tmp"},
		{Host: "/tmp/work", Container: "/work"},
	}
	script := "set -eu\nmkdir -p /work/tmp/colmap\ncolmap automatic_reconstructor --workspace_path /work/tmp/colmap --image_path /work/in/images\ncp /work/tmp/colmap/meshed.ply /work/out/model.ply"
	got := rewriteScriptMounts(script, mounts, true)
	for _, want := range []string{
		"mkdir -p /tmp/work/tmp/colmap",
		"--workspace_path /tmp/work/tmp/colmap",
		"--image_path /tmp/work/in/images",
		"cp /tmp/work/tmp/colmap/meshed.ply /tmp/work/out/model.ply",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("rewritten script missing %q:\n%s", want, got)
		}
	}
}

func TestSplitShellTokens(t *testing.T) {
	got := splitShellTokens(`colmap automatic_reconstructor --workspace_path "C:\my dir\tmp" --quality 'low'`)
	want := []string{"colmap", "automatic_reconstructor", "--workspace_path", `C:\my dir\tmp`, "--quality", "low"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("token[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRunNativeShellScriptBuiltinsAndExit(t *testing.T) {
	root := t.TempDir()
	inDir := filepath.Join(root, "in")
	outDir := filepath.Join(root, "out")
	tmpDir := filepath.Join(root, "tmp")
	_ = os.MkdirAll(inDir, 0o755)
	_ = os.MkdirAll(outDir, 0o755)
	_ = os.WriteFile(filepath.Join(inDir, "sample.ply"), []byte("ply\nend_header\n"), 0o644)

	mounts := []sandbox.Mount{
		{Host: inDir, Container: "/work/in"},
		{Host: outDir, Container: "/work/out"},
		{Host: tmpDir, Container: "/work/tmp"},
		{Host: root, Container: "/work"},
	}

	script := strings.Join([]string{
		"set -eu",
		"# comment line",
		"export FOO=bar",
		"mkdir -p /work/tmp/sparse/0 /work/out/cameras",
		"test -d /work/tmp/sparse/0 || { echo 'missing sparse' >&2; exit 3; }",
		"cp /work/in/sample.ply /work/out/model.ply",
	}, "\n")

	var buf bytes.Buffer
	code := runNativeShellScript(context.Background(), script, mounts, os.Environ(), root, func(name string) (string, error) {
		return name, nil
	}, &buf, nil)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d: %s", code, buf.String())
	}
	data, err := os.ReadFile(filepath.Join(outDir, "model.ply"))
	if err != nil || string(data) != "ply\nend_header\n" {
		t.Fatalf("unexpected model.ply: %q, err=%v", string(data), err)
	}

	// Failing test -d returns custom exit code and error message
	buf.Reset()
	failCode := runNativeShellScript(
		context.Background(),
		"test -d /work/tmp/does-not-exist || { echo 'COLMAP registered too few photos' >&2; exit 3; }",
		mounts, os.Environ(), root, func(name string) (string, error) { return name, nil }, &buf, nil,
	)
	if failCode != 3 || !strings.Contains(buf.String(), "COLMAP registered too few photos") {
		t.Fatalf("expected exit 3 with message, got code=%d out=%q", failCode, buf.String())
	}

	// Execute real subprocess via native shell script + Native.Start fallback when sh is unavailable
	buf.Reset()
	subCode := runNativeShellScript(
		context.Background(),
		"echo hello-colmap",
		mounts, os.Environ(), root, func(name string) (string, error) { return "/bin/echo", nil }, &buf, nil,
	)
	if subCode != 0 || !strings.Contains(buf.String(), "hello-colmap") {
		t.Fatalf("expected subprocess echo exit 0, got %d: %q", subCode, buf.String())
	}

	// Error paths: missing binary, invalid cp, cancelled context
	buf.Reset()
	if code := runNativeShellScript(context.Background(), "nonexistent-tool --flag", mounts, os.Environ(), root, func(name string) (string, error) {
		return "", os.ErrNotExist
	}, &buf, nil); code != 127 {
		t.Fatalf("expected 127 on resolve failure, got %d", code)
	}
	if code := runNativeShellScript(context.Background(), "cp only-one-arg", mounts, os.Environ(), root, func(name string) (string, error) {
		return name, nil
	}, &buf, nil); code != 1 {
		t.Fatalf("expected 1 on bad cp args, got %d", code)
	}
	if code := runNativeShellScript(context.Background(), "cp /work/in/missing.ply /work/out/x.ply", mounts, os.Environ(), root, func(name string) (string, error) {
		return name, nil
	}, &buf, nil); code != 1 {
		t.Fatalf("expected 1 on missing cp src, got %d", code)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if code := runNativeShellScript(cancelled, "mkdir -p /work/tmp/z", mounts, os.Environ(), root, func(name string) (string, error) {
		return name, nil
	}, &buf, nil); code != 130 {
		t.Fatalf("expected 130 on cancelled ctx, got %d", code)
	}

	// Native.Start exercises built-in shell script execution when LookPath cannot find `sh`
	n := NewNative(sandbox.Policy{HostCPUs: 2, HostMemoryMB: 4096}, nil)
	n.LookPath = func(file string) (string, error) { return "", os.ErrNotExist }
	h, err := n.Start(context.Background(), sandbox.Spec{
		Command: []string{"sh", "-c", "mkdir -p /work/tmp/native-test\ncp /work/in/sample.ply /work/out/copied.ply"},
		Mounts:  mounts,
	})
	if err != nil {
		t.Fatalf("Native.Start builtin shell failed: %v", err)
	}
	for range h.Lines() {
	}
	if code := h.Wait(); code != 0 {
		t.Fatalf("Native.Start builtin shell exited %d", code)
	}
	if _, err := os.Stat(filepath.Join(outDir, "copied.ply")); err != nil {
		t.Fatalf("copied.ply missing: %v", err)
	}
}
