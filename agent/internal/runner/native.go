package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
	"github.com/TBS093A/xgpu-agent/agent/internal/usage"
)

// Native runs workload commands directly on the host OS (Windows or Linux) without Docker.
// Container mount paths (e.g. /work) in command arguments and environment variables are rewritten
// to their real host directories, and executables (blender, ffmpeg, python3/python, etc.) are
// resolved through operator-configured NativeTools overrides or PATH.
type Native struct {
	Policy      sandbox.Policy
	Tools       map[string]string
	StopTimeout time.Duration
	LookPath    func(file string) (string, error)
	// Python builds the environments of commands that start python and carry a runtime (AI
	// workloads); nil runs the host's python as it is. See EnablePython.
	Python *pyenv.Manager
	// ToolsDir is the root under the agent's WorkDir where remotely provisioned native tools
	// (blender, ffmpeg) are installed and discovered without administrator privileges.
	ToolsDir string
	// ToolInstaller performs remote native tool installations when ToolsDir is configured.
	ToolInstaller *ToolInstaller
}

// NewNative constructs a Native host process runner (no Docker required).
func NewNative(policy sandbox.Policy, tools map[string]string) *Native {
	normalized := make(map[string]string, len(tools))
	for k, v := range tools {
		normalized[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return &Native{
		Policy:      policy,
		Tools:       normalized,
		StopTimeout: 10 * time.Second,
	}
}

// EnableTools configures the managed directory under <workDir>/tools where remotely provisioned
// host tools (blender, ffmpeg) are installed and automatically discovered.
func (n *Native) EnableTools(workDir string) {
	if strings.TrimSpace(workDir) == "" {
		return
	}
	n.ToolsDir = filepath.Join(workDir, "tools")
	n.ToolInstaller = &ToolInstaller{Root: n.ToolsDir}
}

// ContainerUser returns nil because native processes always run as the agent's OS user.
func (n *Native) ContainerUser() *sandbox.User { return nil }

// CleanupOrphans is a no-op for the native runner; child processes are stopped cleanly on Shutdown.
func (n *Native) CleanupOrphans(_ context.Context) {}

// Start launches the workload natively on the host without Docker.
func (n *Native) Start(_ context.Context, spec sandbox.Spec) (Handle, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("native runner: empty command")
	}
	res, err := n.Policy.ResolveSpecResources(spec)
	if err != nil {
		return nil, err
	}

	mounts := sortedMounts(spec.Mounts)
	managedTorchrun := n.Python != nil && spec.Python != nil && isTorchrun(spec.Command[0])
	managedPython := n.Python != nil && spec.Python != nil && (isPython(spec.Command[0]) || managedTorchrun)
	shellScript := isShellScriptCommand(spec.Command)
	useBuiltinShell := false
	exe := ""
	if !managedPython {
		if shellScript && runtime.GOOS == "windows" {
			// On native Windows, execute POSIX `sh -c` scripts via our cross-platform runner so
			// mount paths (C:\...) are never mangled by MSYS2 and Git Bash is not required.
			useBuiltinShell = true
		} else if exe, err = n.resolveExecutable(spec.Command[0], mounts); err != nil {
			if shellScript {
				useBuiltinShell = true
			} else {
				return nil, err
			}
		}
	}
	args := make([]string, 0, len(spec.Command)+2)
	if managedTorchrun {
		args = append(args, "-m", "torch.distributed.run")
	}
	for i, arg := range spec.Command[1:] {
		if shellScript && i == 1 {
			args = append(args, rewriteScriptMounts(arg, mounts, true))
		} else {
			args = append(args, rewriteMountPath(arg, mounts))
		}
	}
	env := buildNativeEnv(os.Environ(), spec.AllEnv(), mounts, spec.GPUUUIDs, res.GPUs)
	if n.ToolsDir != "" {
		env = append(env, "XGPU_TOOLS_DIR="+n.ToolsDir)
		if llamaBin := findManagedTool(n.ToolsDir, "llama-cpp"); llamaBin != "" {
			env = append(env, "XGPU_LLAMA_SERVER_BIN="+llamaBin)
			env = prependPathDir(env, filepath.Dir(llamaBin))
		}
		if colmapBin := findManagedTool(n.ToolsDir, "colmap"); colmapBin != "" {
			env = append(env, "XGPU_COLMAP_BIN="+colmapBin)
			env = prependPathDir(env, filepath.Dir(colmapBin))
		}
	}
	stopFile := rewriteMountPath(spec.Env["XGPU_STOP_FILE"], mounts)

	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &nativeHandle{
		stopTimeout: n.StopTimeout,
		stopFile:    stopFile,
		cancel:      cancel,
		lines:       make(chan string, 256),
		done:        make(chan struct{}),
	}
	start := func(exe string) (*exec.Cmd, error) {
		runEnv := env
		if managedPython {
			runEnv = prependPathDir(env, filepath.Dir(exe))
		}
		slog.Info("starting native process", "exe", exe, "command", summarizeCommand(exe, args))
		cmd := exec.Command(exe, args...)
		prepareNativeCmd(cmd)
		if len(mounts) > 0 {
			// Use the shortest container mount (typically /work) as the process working directory.
			cmd.Dir = mounts[len(mounts)-1].Host
		}
		cmd.Env = runEnv
		cmd.Stdout = writer
		cmd.Stderr = writer
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		h.setCmd(cmd)
		return cmd, nil
	}
	finish := func(code int) {
		h.code = code
		_ = writer.Close()
		cancel()
		close(h.done)
	}

	if useBuiltinShell {
		workDir := ""
		if len(mounts) > 0 {
			workDir = mounts[len(mounts)-1].Host
		}
		go func() {
			code := runNativeShellScript(
				ctx,
				spec.Command[2],
				mounts,
				env,
				workDir,
				func(name string) (string, error) { return n.resolveExecutable(name, mounts) },
				writer,
				func(cmd *exec.Cmd) { h.setCmd(cmd) },
			)
			finish(code)
		}()
	} else if !managedPython {
		cmd, err := start(exe)
		if err != nil {
			_ = writer.Close()
			_ = reader.Close()
			cancel()
			return nil, err
		}
		go func() { finish(exitCode(cmd.Wait())) }()
	} else {
		// Build (or reuse) the job's Python environment first; its output is the attempt's log.
		go func() {
			python, err := n.Python.Ensure(ctx, *spec.Python, writer)
			if err == nil && ctx.Err() != nil {
				err = ctx.Err()
			}
			var cmd *exec.Cmd
			if err == nil {
				cmd, err = start(python)
			}
			if err != nil {
				fmt.Fprintf(writer, "xgpu-agent: python environment: %v\n", err)
				finish(1)
				return
			}
			finish(exitCode(cmd.Wait()))
		}()
	}
	go h.read(reader)
	return h, nil
}

// baseExecutableName returns the lower-case executable stem across both Unix and Windows paths.
func baseExecutableName(executable string) string {
	normalized := strings.ReplaceAll(executable, `\`, "/")
	return strings.ToLower(strings.TrimSuffix(path.Base(normalized), ".exe"))
}

// isPython says whether a command starts the Python interpreter (python, python3, python.exe).
func isPython(executable string) bool {
	base := baseExecutableName(executable)
	return base == "python" || base == "python3"
}

// isTorchrun says whether a command invokes PyTorch's distributed launcher (torchrun).
func isTorchrun(executable string) bool {
	return baseExecutableName(executable) == "torchrun"
}

// prependPathDir prepends dir to PATH inside env so subprocesses launched by a managed venv
// (e.g. torchrun or python child scripts) resolve executables from the same venv first.
func prependPathDir(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	out := append([]string(nil), env...)
	for i, entry := range out {
		if sameEnvKey(envKey(entry), "PATH") {
			key := envKey(entry)
			val := entry[len(key)+1:]
			if val == "" {
				out[i] = key + "=" + dir
			} else {
				out[i] = key + "=" + dir + string(os.PathListSeparator) + val
			}
			return out
		}
	}
	return append(out, "PATH="+dir)
}

func (n *Native) resolveExecutable(raw string, mounts []sandbox.Mount) (string, error) {
	rewritten := rewriteMountPath(raw, mounts)
	if rewritten != raw {
		return rewritten, nil
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(raw), ".exe"))
	if custom, ok := n.Tools[base]; ok && custom != "" {
		return custom, nil
	}
	// Map python3 <-> python seamlessly when configured under the alias.
	if base == "python3" {
		if custom, ok := n.Tools["python"]; ok && custom != "" {
			return custom, nil
		}
	}
	pathLook := n.LookPath
	if pathLook == nil {
		pathLook = exec.LookPath
	}
	storeAlias := false
	look := func(name string) (string, error) {
		found, err := pathLook(name)
		if err == nil && isStoreAppAlias(found) {
			storeAlias = true
			return "", errors.New("Microsoft Store app alias")
		}
		return found, err
	}
	if found, err := look(raw); err == nil {
		return found, nil
	}
	if base == "python3" {
		if found, err := look("python"); err == nil {
			return found, nil
		}
	}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(raw), ".exe") {
		if found, err := look(raw + ".exe"); err == nil {
			return found, nil
		}
	}
	if managed := findManagedTool(n.ToolsDir, base); managed != "" {
		return managed, nil
	}
	if base == "llama-server" {
		if managed := findManagedTool(n.ToolsDir, "llama-cpp"); managed != "" {
			return managed, nil
		}
	}
	if n.LookPath == nil {
		if discovered := discoverToolExecutable(base); discovered != "" {
			return discovered, nil
		}
	}
	if storeAlias {
		return "", fmt.Errorf("native runner: %q is only the Microsoft Store app alias (WindowsApps), not an installed program: install it or set its path in XGPU_NATIVE_TOOLS", raw)
	}
	return "", fmt.Errorf("native runner: executable %q not found in PATH or XGPU_NATIVE_TOOLS", raw)
}

// isStoreAppAlias reports a Windows "App execution alias" (…\Microsoft\WindowsApps\python.exe):
// a stub that opens the Microsoft Store and exits 9009 instead of running the program.
func isStoreAppAlias(path string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	return strings.Contains(normalized, "/microsoft/windowsapps/")
}

// nativeToolOf names the host program a workload's command starts with when it runs natively.
// Workloads not listed run without a host tool the agent can check up front.
var nativeToolOf = map[string]string{
	"blender-render":    "blender",
	"blender-synthetic": "blender",
	"gltf-preview":      "gltf-preview",
	"video-encode":      "ffmpeg",
	"photogrammetry":    "colmap",
	"batch-inference":   "python",
	"inference-server":  "python",
	"image-generation":  "python",
	"lora-finetune":     "python",
	"model-quantize":    "python",
	"pytorch-ddp":       "python",
	"diloco":            "python",
}

// SupportedCapabilities keeps the capabilities whose host tool resolves, so the scheduler does not
// send this node work that would fail at once ("python" not installed, only a Store alias, ...).
// The dropped ones are returned so the agent can say why.
func (n *Native) SupportedCapabilities(capabilities []string) (kept []string, missing map[string]string) {
	missing = map[string]string{}
	for _, capability := range capabilities {
		tool, needsTool := nativeToolOf[capability]
		if !needsTool {
			kept = append(kept, capability)
			continue
		}
		if tool == "python" && n.Python != nil {
			kept = append(kept, capability) // the agent builds the Python of each job itself
			continue
		}
		if _, err := n.resolveExecutable(tool, nil); err != nil {
			missing[capability] = err.Error()
			continue
		}
		kept = append(kept, capability)
	}
	return kept, missing
}

func sortedMounts(mounts []sandbox.Mount) []sandbox.Mount {
	cp := make([]sandbox.Mount, len(mounts))
	copy(cp, mounts)
	// Longest container prefix first so /work/output matches before /work.
	sort.Slice(cp, func(i, j int) bool {
		return len(cp[i].Container) > len(cp[j].Container)
	})
	return cp
}

func rewriteMountPath(value string, mounts []sandbox.Mount) string {
	for _, m := range mounts {
		prefix := strings.TrimRight(m.Container, "/")
		if prefix == "" {
			continue
		}
		if value == prefix {
			return m.Host
		}
		if strings.HasPrefix(value, prefix+"/") {
			rel := strings.TrimPrefix(value, prefix+"/")
			return filepath.Join(m.Host, filepath.FromSlash(rel))
		}
		// Handle flags like --output=/work/out.png
		if idx := strings.Index(value, "="+prefix); idx >= 0 {
			after := value[idx+1+len(prefix):]
			if after == "" || strings.HasPrefix(after, "/") {
				rel := strings.TrimPrefix(after, "/")
				target := m.Host
				if rel != "" {
					target = filepath.Join(m.Host, filepath.FromSlash(rel))
				}
				return value[:idx+1] + target
			}
		}
	}
	return value
}

// buildNativeEnv is the whole environment of a native workload: allowlisted host variables (never
// the agent's XGPU_* settings, see native_env.go), then the assignment's env (XGPU_ATTEMPT_ID,
// XGPU_RANK, ... set by the agent itself) with mount paths rewritten, then the GPU pin.
func buildNativeEnv(base []string, overrides map[string]string, mounts []sandbox.Mount, gpuUUIDs []string, gpuPolicy string) []string {
	env := filterHostEnv(base)
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = setEnv(env, k, rewriteMountPath(overrides[k], mounts))
	}
	ids := ""
	if len(gpuUUIDs) > 0 {
		ids = strings.Join(gpuUUIDs, ",")
	} else if strings.HasPrefix(gpuPolicy, "device=") {
		ids = strings.TrimPrefix(gpuPolicy, "device=")
	}
	if ids != "" {
		env = setEnv(env, "CUDA_VISIBLE_DEVICES", ids)
		env = setEnv(env, "NVIDIA_VISIBLE_DEVICES", ids)
	}
	return env
}

// setEnv replaces key in env (or appends it), so a later value never hides behind an earlier one.
func setEnv(env []string, key, value string) []string {
	for i, entry := range env {
		if sameEnvKey(envKey(entry), key) {
			env[i] = key + "=" + value
			return env
		}
	}
	return append(env, key+"="+value)
}

type nativeHandle struct {
	stopTimeout time.Duration
	stopFile    string             // cross-platform graceful stop marker (XGPU_STOP_FILE) for Windows & Linux
	cancel      context.CancelFunc // stops the environment build before the process starts
	mu          sync.Mutex
	cmd         *exec.Cmd // nil while the Python environment is being built
	lines       chan string
	done        chan struct{}
	code        int
	stopOnce    sync.Once
}

func (h *nativeHandle) setCmd(cmd *exec.Cmd) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cmd = cmd
}

func (h *nativeHandle) process() *os.Process {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cmd == nil {
		return nil
	}
	return h.cmd.Process
}

func (h *nativeHandle) read(r io.Reader) {
	defer close(h.lines)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		h.lines <- strings.TrimRight(scanner.Text(), "\r")
	}
	_, _ = io.Copy(io.Discard, r)
}

func (h *nativeHandle) Lines() <-chan string { return h.lines }

// UsageTarget is the workload's process tree; zero while its Python environment is being built.
func (h *nativeHandle) UsageTarget() usage.Target {
	if p := h.process(); p != nil {
		return usage.Target{PID: p.Pid}
	}
	return usage.Target{}
}

func (h *nativeHandle) Wait() int {
	<-h.done
	return h.code
}

func (h *nativeHandle) Stop() {
	h.StopWithGrace(h.stopTimeout)
}

func (h *nativeHandle) StopWithGrace(grace time.Duration) {
	h.stopOnce.Do(func() {
		select {
		case <-h.done:
			return
		default:
		}
		if h.cancel != nil {
			h.cancel() // an environment build still running stops; a started process is not affected
		}
		if h.stopFile != "" {
			_ = os.WriteFile(h.stopFile, []byte("stop\n"), 0o600)
		}
		if p := h.process(); p != nil {
			interruptProcessTree(p) // signals process group on Unix; Windows workloads observe XGPU_STOP_FILE
		}
		timeout := grace
		if timeout <= 0 {
			timeout = h.stopTimeout
		}
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		select {
		case <-h.done:
		case <-time.After(timeout):
			if p := h.process(); p != nil {
				killProcessTree(p)
			}
			<-h.done
		}
	})
}
