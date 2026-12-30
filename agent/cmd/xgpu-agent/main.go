// Command xgpu-agent is the node agent: it registers the node with the xgpu backend, pulls
// attempts with heartbeats and runs each one in a sandboxed docker container. Settings come from
// XGPU_* environment variables (see README). Exit status: 0 stopped, 2 bad settings or a
// rejected server token.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/agent"
	"github.com/TBS093A/xgpu-agent/agent/internal/cache"
	"github.com/TBS093A/xgpu-agent/agent/internal/config"
	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
	"github.com/TBS093A/xgpu-agent/agent/internal/runner"
	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
	"github.com/TBS093A/xgpu-agent/agent/internal/sysinfo"
	"github.com/TBS093A/xgpu-agent/agent/internal/transfer"
	"github.com/TBS093A/xgpu-agent/agent/internal/usage"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "version":
			fmt.Println("xgpu-agent", version)
			return
		case "bootstrap":
			os.Exit(runBootstrap(os.Args[2:]))
		}
	}
	os.Exit(run())
}

func runBootstrap(args []string) int {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	runnerFlag := fs.String("runner", defaultEnv("XGPU_RUNNER", "auto"), "runner mode: auto, native, or docker")
	workDir := fs.String("work-dir", defaultEnv("XGPU_WORK_DIR", "/var/lib/xgpu-agent"), "agent work directory for managed Python environments")
	dockerBin := fs.String("docker", defaultEnv("XGPU_DOCKER_BIN", "docker"), "docker binary path")
	gpusFlag := fs.String("gpus", defaultEnv("XGPU_GPUS", "auto"), "GPU visibility: auto, none, all, or device=...")
	pyVersion := fs.String("python", pyenv.DefaultPythonVersion, "Python minor version to pre-install in native mode")
	allImages := fs.Bool("all-images", false, "docker mode: also pull optional photogrammetry and ci-runner images")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := config.Config{
		Runner:           strings.ToLower(strings.TrimSpace(*runnerFlag)),
		WorkDir:          strings.TrimSpace(*workDir),
		Docker:           strings.TrimSpace(*dockerBin),
		GPUs:             strings.TrimSpace(*gpusFlag),
		ContainerUser:    "auto",
		ContainerNetwork: "none",
		GangNetwork:      "host",
		GangShmSize:      "1g",
		PidsLimit:        4096,
	}
	if cfg.Runner != "docker" && cfg.Runner != "native" && cfg.Runner != "auto" {
		fmt.Fprintf(os.Stderr, "xgpu-agent bootstrap: --runner must be docker, native, or auto, got %q\n", cfg.Runner)
		return 2
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o750); err != nil {
		fmt.Fprintln(os.Stderr, "xgpu-agent bootstrap:", err)
		return 2
	}
	policy, err := sandbox.BuildPolicy(cfg, sysinfo.HostFacts())
	if err != nil {
		fmt.Fprintln(os.Stderr, "xgpu-agent bootstrap:", err)
		return 2
	}
	execRunner, mode := selectRunner(cfg, policy)
	provisioner, ok := execRunner.(runner.Provisioner)
	if !ok {
		fmt.Fprintln(os.Stderr, "xgpu-agent bootstrap: runner does not support provisioning")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := runner.Bootstrap(ctx, provisioner, runner.BootstrapOptions{
		RunnerMode:    mode,
		PythonVersion: *pyVersion,
		AllImages:     *allImages,
	}, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "xgpu-agent bootstrap:", err)
		return 1
	}
	return 0
}

func defaultEnv(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func logLevel(name string) slog.Level {
	var level slog.Level
	if level.UnmarshalText([]byte(strings.ToUpper(strings.TrimSpace(name)))) != nil {
		return slog.LevelInfo
	}
	return level
}

func selectRunner(cfg config.Config, policy sandbox.Policy) (runner.Runner, string) {
	mode := cfg.Runner
	if mode == "auto" {
		if _, err := exec.LookPath(cfg.Docker); err == nil {
			mode = "docker"
		} else {
			mode = "native"
			slog.Warn("XGPU_RUNNER=auto found no Docker: workloads run as host processes without container isolation; set XGPU_RUNNER explicitly to silence this")
		}
	}
	if mode == "native" {
		native := runner.NewNative(policy, cfg.NativeTools)
		native.EnablePython(cfg.WorkDir)
		native.EnableTools(cfg.WorkDir)
		return native, "native"
	}
	return runner.NewDocker(policy, cfg.Docker), "docker"
}

func run() int {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel(os.Getenv("XGPU_LOG_LEVEL"))})))
	cfg, err := config.FromEnv(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "xgpu-agent:", err)
		return 2
	}
	policy, err := sandbox.BuildPolicy(cfg, sysinfo.HostFacts())
	if err != nil {
		fmt.Fprintln(os.Stderr, "xgpu-agent:", err)
		return 2
	}
	gpus := policy.GPUs
	if gpus == "" {
		gpus = "none"
	}
	execRunner, runnerMode := selectRunner(cfg, policy)
	if native, ok := execRunner.(*runner.Native); ok {
		kept, missing := native.SupportedCapabilities(cfg.Capabilities)
		for capability, reason := range missing {
			slog.Warn("capability not offered: its host tool is missing", "capability", capability, "reason", reason)
		}
		cfg.Capabilities = kept
	}
	slog.Info("xgpu-agent "+version, "runner", runnerMode, "user", policy.User, "gpus", gpus, "network", policy.Network,
		"read_only", policy.ReadOnly, "host_cpus", policy.HostCPUs, "host_memory_mb", policy.HostMemoryMB)
	if err := os.MkdirAll(cfg.WorkDir, 0o750); err != nil {
		fmt.Fprintln(os.Stderr, "xgpu-agent:", err)
		return 2
	}

	// Capture executable path BEFORE any self-upgrade rename so Linux /proc/self/exe (deleted) never breaks respawn.
	initialExePath, _ := os.Executable()
	if initialExePath != "" {
		if resolved, evalErr := filepath.EvalSymlinks(initialExePath); evalErr == nil {
			initialExePath = resolved
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var upgradeRestart atomic.Bool
	var desktopUpgradeExit atomic.Bool
	client := protocol.NewClient(cfg.BackendURL, cfg.ServerToken, 60*time.Second)
	metrics := &sysinfo.Metrics{}
	a := agent.New(cfg, client, execRunner, transfer.NewHTTP(), sysinfo.Inventory, metrics.Collect)
	a.OnUpgradeRestart = func() {
		upgradeRestart.Store(true)
		stop()
	}
	a.OnDesktopUpgradeRestart = func(installerPath string, supervised bool) {
		if supervised {
			desktopUpgradeExit.Store(true)
			stop()
			return
		}
		if err := agent.LaunchDetachedDesktopInstaller(installerPath); err != nil {
			slog.Warn("failed to launch detached desktop installer", "installer", installerPath, "error", err)
			return
		}
		slog.Info("launched detached desktop installer; stopping agent for upgrade", "installer", installerPath)
		stop()
	}
	if cfg.CacheMaxGB > 0 {
		artCache, err := cache.New(filepath.Join(cfg.WorkDir, "cache"), int64(cfg.CacheMaxGB)<<30)
		if err != nil {
			slog.Warn("artifact cache disabled", "error", err)
		} else {
			a.SetCache(artCache)
		}
	}
	a.Version, a.RunnerMode = version, runnerMode
	a.DesktopVersion = strings.TrimSpace(os.Getenv("XGPU_DESKTOP_VERSION"))
	a.Usage = usage.NewSampler()
	a.Networks = func() []protocol.NetworkInterface {
		raw := sysinfo.NetworkInterfaces()
		out := make([]protocol.NetworkInterface, 0, len(raw))
		for _, nic := range raw {
			out = append(out, protocol.NetworkInterface{
				Name:      nic.Name,
				IP:        nic.IP,
				CIDR:      nic.CIDR,
				Subnet:    nic.Subnet,
				Kind:      nic.Kind,
				SpeedMbps: nic.SpeedMbps,
				IsPrivate: nic.IsPrivate,
			})
		}
		return out
	}
	if err := a.Run(ctx); err != nil {
		slog.Error(err.Error() + ": check XGPU_SERVER_TOKEN")
		return 2
	}
	if desktopUpgradeExit.Load() {
		slog.Info("exiting with desktop-upgrade code for supervisor", "code", agent.DesktopUpgradeExitCode)
		return agent.DesktopUpgradeExitCode
	}
	if upgradeRestart.Load() {
		if strings.TrimSpace(os.Getenv("XGPU_DESKTOP_SUPERVISED")) == "1" {
			slog.Info("exiting with restart code for supervisor", "code", agent.UpgradeRestartExitCode)
			return agent.UpgradeRestartExitCode
		}
		exe := initialExePath
		if exe == "" {
			exe, _ = os.Executable()
		}
		if exe != "" {
			cmd := exec.Command(exe, os.Args[1:]...)
			cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
			if startErr := cmd.Start(); startErr != nil {
				slog.Warn("failed to respawn upgraded agent; rely on service manager", "error", startErr)
				return agent.UpgradeRestartExitCode
			}
			slog.Info("spawned upgraded agent process", "pid", cmd.Process.Pid, "exe", exe)
		}
	}
	return 0
}
