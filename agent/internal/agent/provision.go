package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
	"github.com/TBS093A/xgpu-agent/agent/internal/runner"
)

const provisionTimeout = 30 * time.Minute

// ProvisionReporter is an optional Backend capability for reporting node provisioning progress.
type ProvisionReporter interface {
	SendProvisionEvent(ctx context.Context, provisionID string, event protocol.ProvisionEvent) error
}

// lineRingWriter captures stdout/stderr output into bounded log lines without unbounded RAM growth.
type lineRingWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	lines []string
	limit int
}

func newLineRingWriter(limit int) *lineRingWriter {
	return &lineRingWriter{limit: limit}
}

func (w *lineRingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(string(data[:idx]), "\r")
		w.buf.Next(idx + 1)
		w.appendLine(line)
	}
	return len(p), nil
}

func (w *lineRingWriter) appendLine(line string) {
	if line == "" {
		return
	}
	w.lines = append(w.lines, line)
	if len(w.lines) > w.limit {
		w.lines = w.lines[len(w.lines)-w.limit:]
	}
}

func (w *lineRingWriter) Lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		w.appendLine(strings.TrimRight(w.buf.String(), "\r"))
		w.buf.Reset()
	}
	return append([]string(nil), w.lines...)
}

// launchProvisions deduplicates and starts any newly received provisioning directives in the background.
func (a *Agent) launchProvisions(directives []protocol.ProvisionDirective) {
	if len(directives) == 0 {
		return
	}
	var toStart []protocol.ProvisionDirective
	a.mu.Lock()
	if a.provisions == nil {
		a.provisions = map[string]struct{}{}
	}
	for _, dir := range directives {
		if dir.ID == "" {
			continue
		}
		if _, active := a.provisions[dir.ID]; active {
			continue
		}
		a.provisions[dir.ID] = struct{}{}
		toStart = append(toStart, dir)
	}
	a.mu.Unlock()

	for _, dir := range toStart {
		a.running.Add(1)
		go func(d protocol.ProvisionDirective) {
			defer a.running.Done()
			defer func() {
				a.mu.Lock()
				delete(a.provisions, d.ID)
				a.mu.Unlock()
				a.wakeUp()
			}()
			a.runProvision(d)
		}(dir)
	}
}

func (a *Agent) runProvision(dir protocol.ProvisionDirective) {
	reporter, hasReporter := a.backend.(ProvisionReporter)
	report := func(ev protocol.ProvisionEvent) {
		if !hasReporter {
			return
		}
		rctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := reporter.SendProvisionEvent(rctx, dir.ID, ev); err != nil {
			slog.Warn("provision event report failed", "provision", dir.ID, "status", ev.Status, "error", err)
		}
	}

	slog.Info("provisioning node runtime", "provision", dir.ID, "kind", dir.Kind)
	report(protocol.ProvisionEvent{Status: protocol.StatusRunning})

	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()
	logs := newLineRingWriter(protocol.MaxLogLinesPerEvent)

	if dir.Kind == "agent_upgrade" {
		updater := a.SelfUpdater
		if updater == nil {
			updater = &SelfUpdater{}
		}
		result, err := updater.Upgrade(ctx, a.Version, dir.Version, logs)
		lines := logs.Lines()
		if err != nil {
			msg := fmt.Sprintf("%v", err)
			slog.Warn("agent self-upgrade failed", "provision", dir.ID, "error", err)
			report(protocol.ProvisionEvent{Status: protocol.StatusFailed, LogLines: lines, Error: &msg, Result: result})
			return
		}
		slog.Info("agent self-upgrade succeeded; requesting restart", "provision", dir.ID, "target", result["target_version"])
		report(protocol.ProvisionEvent{Status: protocol.StatusSucceeded, LogLines: lines, Result: result})
		if a.OnUpgradeRestart != nil {
			go a.OnUpgradeRestart()
		}
		return
	}

	if dir.Kind == "desktop_upgrade" {
		updater := a.DesktopUpdater
		if updater == nil {
			updater = &DesktopUpdater{}
		}
		result, err := updater.Upgrade(ctx, a.DesktopVersion, dir.Version, logs)
		lines := logs.Lines()
		if err != nil {
			msg := fmt.Sprintf("%v", err)
			slog.Warn("desktop self-upgrade failed", "provision", dir.ID, "error", err)
			report(protocol.ProvisionEvent{Status: protocol.StatusFailed, LogLines: lines, Error: &msg, Result: result})
			return
		}
		installerPath, _ := result["installer_path"].(string)
		supervised, _ := result["supervised"].(bool)
		restarting, _ := result["restarting"].(bool)
		slog.Info("desktop self-upgrade verified", "provision", dir.ID, "target", result["target_version"], "supervised", supervised, "restarting", restarting)
		report(protocol.ProvisionEvent{Status: protocol.StatusSucceeded, LogLines: lines, Result: result})
		if restarting && a.OnDesktopUpgradeRestart != nil {
			go a.OnDesktopUpgradeRestart(installerPath, supervised)
		}
		return
	}

	provisioner, ok := a.runner.(runner.Provisioner)
	if !ok {
		msg := "agent runner does not support remote provisioning"
		report(protocol.ProvisionEvent{Status: protocol.StatusFailed, Error: &msg})
		return
	}

	result, err := provisioner.Provision(ctx, runner.ProvisionRequest{
		Kind:   dir.Kind,
		Python: dir.Python,
		Image:  dir.Image,
		Tools:  dir.Tools,
	}, logs)
	lines := logs.Lines()
	if err != nil {
		msg := fmt.Sprintf("%v", err)
		slog.Warn("node provisioning failed", "provision", dir.ID, "kind", dir.Kind, "error", err)
		report(protocol.ProvisionEvent{
			Status:   protocol.StatusFailed,
			LogLines: lines,
			Error:    &msg,
			Result:   result,
		})
		return
	}
	slog.Info("node provisioning succeeded", "provision", dir.ID, "kind", dir.Kind)
	report(protocol.ProvisionEvent{
		Status:   protocol.StatusSucceeded,
		LogLines: lines,
		Result:   result,
	})
}
