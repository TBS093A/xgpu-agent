package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/config"
	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
	"github.com/TBS093A/xgpu-agent/agent/internal/pyenv"
	"github.com/TBS093A/xgpu-agent/agent/internal/runner"
)

type provisioningBackend struct {
	*fakeBackend
	pmu     sync.Mutex
	pevents map[string][]protocol.ProvisionEvent
}

func (b *provisioningBackend) SendProvisionEvent(_ context.Context, provisionID string, event protocol.ProvisionEvent) error {
	b.pmu.Lock()
	defer b.pmu.Unlock()
	if b.pevents == nil {
		b.pevents = map[string][]protocol.ProvisionEvent{}
	}
	b.pevents[provisionID] = append(b.pevents[provisionID], event)
	return nil
}

func (b *provisioningBackend) provisionEvents(id string) []protocol.ProvisionEvent {
	b.pmu.Lock()
	defer b.pmu.Unlock()
	return append([]protocol.ProvisionEvent(nil), b.pevents[id]...)
}

type provisioningRunner struct {
	*fakeRunner
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, req runner.ProvisionRequest, out io.Writer) (map[string]any, error)
}

func (r *provisioningRunner) Provision(ctx context.Context, req runner.ProvisionRequest, out io.Writer) (map[string]any, error) {
	r.mu.Lock()
	r.calls++
	fn := r.fn
	r.mu.Unlock()
	return fn(ctx, req, out)
}

func noopInventory() ([]map[string]any, map[string]any, string) { return nil, nil, "16.0GB" }
func noopMetrics(int) map[string]any                            { return nil }

func TestAgentProvisionDeduplicatesAndReportsEvents(t *testing.T) {
	gate := make(chan struct{})
	dir := protocol.ProvisionDirective{
		ID:     "prov-1",
		Kind:   runner.ProvisionPythonRuntime,
		Python: &pyenv.Runtime{Version: "3.11", Torch: "2.5.1"},
	}
	fb := &provisioningBackend{fakeBackend: newBackend()}
	fb.responses = []protocol.HeartbeatResponse{
		{Provisions: []protocol.ProvisionDirective{dir}, HeartbeatIntervalSeconds: 0.05},
		{Provisions: []protocol.ProvisionDirective{dir}, HeartbeatIntervalSeconds: 0.05},
	}
	fr := &provisioningRunner{
		fakeRunner: &fakeRunner{},
		fn: func(_ context.Context, req runner.ProvisionRequest, out io.Writer) (map[string]any, error) {
			fmt.Fprintf(out, "installing %s\n", req.Python.Version)
			<-gate
			fmt.Fprintln(out, "done")
			return map[string]any{"venv_key": "py3.11-abc"}, nil
		},
	}

	cfg := config.Config{WorkDir: t.TempDir(), LogFlush: 5 * time.Millisecond}
	a := New(cfg, fb, fr, &fakeTransfer{}, noopInventory, noopMetrics)

	// Two consecutive heartbeats carrying the same directive must run it only once.
	if err := a.HeartbeatOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.HeartbeatOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	close(gate)
	a.running.Wait()

	fr.mu.Lock()
	calls := fr.calls
	fr.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected 1 provision execution, got %d", calls)
	}

	events := fb.provisionEvents("prov-1")
	if len(events) != 2 {
		t.Fatalf("expected RUNNING + SUCCEEDED events, got %#v", events)
	}
	if events[0].Status != protocol.StatusRunning || events[1].Status != protocol.StatusSucceeded {
		t.Fatalf("unexpected statuses: %#v", events)
	}
	if events[1].Result["venv_key"] != "py3.11-abc" || len(events[1].LogLines) != 2 {
		t.Fatalf("unexpected final event: %#v", events[1])
	}
}

func TestAgentProvisionReportsFailure(t *testing.T) {
	fb := &provisioningBackend{fakeBackend: newBackend()}
	fb.responses = []protocol.HeartbeatResponse{
		{
			Provisions:               []protocol.ProvisionDirective{{ID: "prov-err", Kind: runner.ProvisionPythonRuntime}},
			HeartbeatIntervalSeconds: 0.05,
		},
	}
	fr := &provisioningRunner{
		fakeRunner: &fakeRunner{},
		fn: func(_ context.Context, _ runner.ProvisionRequest, out io.Writer) (map[string]any, error) {
			fmt.Fprintln(out, "uv pip failed")
			return nil, errors.New("network unreachable")
		},
	}
	cfg := config.Config{WorkDir: t.TempDir(), LogFlush: 5 * time.Millisecond}
	a := New(cfg, fb, fr, &fakeTransfer{}, noopInventory, noopMetrics)

	if err := a.HeartbeatOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.running.Wait()

	events := fb.provisionEvents("prov-err")
	if len(events) != 2 || events[1].Status != protocol.StatusFailed || events[1].Error == nil {
		t.Fatalf("expected FAILED event with error, got %#v", events)
	}
}
