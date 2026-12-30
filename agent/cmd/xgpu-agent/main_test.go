package main

import (
	"log/slog"
	"testing"

	"github.com/TBS093A/xgpu-agent/agent/internal/config"
	"github.com/TBS093A/xgpu-agent/agent/internal/runner"
	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
)

func TestDefaultEnvAndLogLevel(t *testing.T) {
	t.Setenv("XGPU_TEST_KEY", "  custom  ")
	if got := defaultEnv("XGPU_TEST_KEY", "fallback"); got != "custom" {
		t.Fatalf("expected trimmed env value, got %q", got)
	}
	t.Setenv("XGPU_TEST_EMPTY", "   ")
	if got := defaultEnv("XGPU_TEST_EMPTY", "fallback"); got != "fallback" {
		t.Fatalf("expected fallback for blank env, got %q", got)
	}
	if got := logLevel("debug"); got != slog.LevelDebug {
		t.Fatalf("expected debug level, got %v", got)
	}
	if got := logLevel("warn"); got != slog.LevelWarn {
		t.Fatalf("expected warn level, got %v", got)
	}
	if got := logLevel("invalid"); got != slog.LevelInfo {
		t.Fatalf("expected info fallback, got %v", got)
	}
}

func TestSelectRunnerAndBootstrapValidation(t *testing.T) {
	work := t.TempDir()
	rNative, modeNative := selectRunner(config.Config{Runner: "native", WorkDir: work}, sandbox.Policy{})
	if modeNative != "native" {
		t.Fatalf("expected native mode, got %q", modeNative)
	}
	if _, ok := rNative.(*runner.Native); !ok {
		t.Fatalf("expected *runner.Native, got %T", rNative)
	}

	rDocker, modeDocker := selectRunner(config.Config{Runner: "docker", Docker: "docker"}, sandbox.Policy{})
	if modeDocker != "docker" {
		t.Fatalf("expected docker mode, got %q", modeDocker)
	}
	if _, ok := rDocker.(*runner.Docker); !ok {
		t.Fatalf("expected *runner.Docker, got %T", rDocker)
	}

	_, modeAuto := selectRunner(config.Config{Runner: "auto", Docker: "/nonexistent-docker-bin-xyz", WorkDir: work}, sandbox.Policy{})
	if modeAuto != "native" {
		t.Fatalf("expected auto fallback to native, got %q", modeAuto)
	}

	if code := runBootstrap([]string{"--runner", "bogus"}); code != 2 {
		t.Fatalf("expected exit 2 for bogus runner, got %d", code)
	}
	if code := runBootstrap([]string{"--unknown-flag"}); code != 2 {
		t.Fatalf("expected exit 2 for unknown flag, got %d", code)
	}
}
