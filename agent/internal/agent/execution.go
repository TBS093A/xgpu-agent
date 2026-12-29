package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TBS093A/xgpu-agent/agent/internal/attempt"
	"github.com/TBS093A/xgpu-agent/agent/internal/cache"
	"github.com/TBS093A/xgpu-agent/agent/internal/config"
	"github.com/TBS093A/xgpu-agent/agent/internal/progress"
	"github.com/TBS093A/xgpu-agent/agent/internal/protocol"
	"github.com/TBS093A/xgpu-agent/agent/internal/relay"
	"github.com/TBS093A/xgpu-agent/agent/internal/runner"
	"github.com/TBS093A/xgpu-agent/agent/internal/sandbox"
	"github.com/TBS093A/xgpu-agent/agent/internal/transfer"
	"github.com/TBS093A/xgpu-agent/agent/internal/usage"
	"github.com/TBS093A/xgpu-agent/agent/internal/workspace"
)

// Backend is the protocol client as the agent uses it (tests use a fake).
type Backend interface {
	UpdateSelf(ctx context.Context, payload protocol.SelfPayload) (protocol.SelfResponse, error)
	Heartbeat(ctx context.Context, running []int64, metrics map[string]any) (protocol.HeartbeatResponse, error)
	SendEvent(ctx context.Context, attemptID int64, event protocol.Event) (protocol.EventResponse, error)
	ResolveSecrets(ctx context.Context, attemptID int64) (map[string]protocol.Secret, error)
	CredentialProvider
	relay.Backend
}

// errStopped ends an attempt the backend stopped: nothing more is reported.
var errStopped = errors.New("stopped")

// Execution runs one attempt: RUNNING -> download inputs -> container (logs, progress, syncs)
// -> upload outputs -> final status.
type Execution struct {
	assignment protocol.Assignment
	config     config.Config
	backend    Backend
	runner     runner.Runner
	transfer   transfer.Transfer
	cache      *cache.ArtifactCache
	session    *TransferSession
	slots      int // attempt containers sharing the host when this one starts
	finalTries int
	retryDelay time.Duration
	now        func() time.Time

	state       *attempt.State
	parser      *progress.Parser
	batcher     *progress.Batcher
	traceparent string
	ctx         context.Context // cancelled when the attempt is stopped or failed from outside
	cancel      context.CancelFunc

	mu                 sync.Mutex
	handle             runner.Handle
	checkpointGrace    time.Duration
	checkpointDeadline time.Time
	workDir            string
	log                *os.File // full container output, next to (not inside) the container's mount
	outputDir          string
	relay              *relay.Relay
	uploaded           map[string]workspace.Stamp // outputs already uploaded (synced while running)
	syncedAt           time.Time
}

func newExecution(a protocol.Assignment, d deps, slots int) *Execution {
	ctx, cancel := context.WithCancel(context.Background())
	e := &Execution{
		assignment: a, config: d.config, backend: d.backend, runner: d.runner, transfer: d.transfer, cache: d.cache,
		session: newTransferSession(a, d.backend, d.transfer, d.now),
		slots:   slots, finalTries: 8, retryDelay: time.Second, now: d.now,
		state:       attempt.NewState(a.AttemptID),
		parser:      progress.NewParser(a.Progress),
		batcher:     progress.NewBatcher(d.config.LogFlush),
		traceparent: protocol.ChildTraceparent(a.Traceparent),
		ctx:         ctx, cancel: cancel,
		uploaded: map[string]workspace.Stamp{},
	}
	e.syncedAt = e.now()
	return e
}

func (e *Execution) ID() int64 { return e.assignment.AttemptID }

func (e *Execution) Phase() attempt.Phase { return e.state.Phase() }

// Stop: the backend cancelled the attempt (heartbeat cancel or event stop).
func (e *Execution) Stop(reason string) {
	if e.state.Stop(reason) {
		slog.Info("stopping attempt", "attempt", e.ID(), "reason", reason)
		e.teardown()
	}
}

// FailAndStop: the agent shuts down. Reported FAILED, so the task is retried without waiting
// for the lease.
func (e *Execution) FailAndStop(reason string) {
	if e.state.Fail(reason) {
		e.teardown()
	}
}

// CheckpointAndStop: graceful preemption or controlled drain (T04 + S05).
// Writes the cross-platform XGPU_STOP_FILE marker and stops the container/process with a grace
// window so training scripts can flush an emergency checkpoint; Run() then flushes sync_dirs
// (manifest.json last) before reporting CHECKPOINT_SAVED and cleaning up the workspace.
func (e *Execution) CheckpointAndStop(grace time.Duration, reason string) {
	if !e.state.Checkpoint(reason) {
		return
	}
	if grace <= 0 {
		grace = 30 * time.Second
	}
	deadline := e.now().Add(grace)
	e.mu.Lock()
	e.checkpointGrace = grace
	e.checkpointDeadline = deadline
	workDir := e.workDir
	e.mu.Unlock()
	if workDir != "" {
		_ = os.WriteFile(filepath.Join(workDir, ".xgpu-stop"), []byte(reason+"\n"), 0o600)
	}
	// Reserve 75% of the grace window for the workload to save its checkpoint and the rest
	// (plus any unused process time) for uploading synced checkpoint files.
	processGrace := grace * 3 / 4
	if processGrace < time.Second {
		processGrace = grace
	}
	slog.Info("checkpointing and stopping attempt", "attempt", e.ID(), "reason", reason, "grace", grace, "process_grace", processGrace)
	e.teardownWithGrace(processGrace)
}

func (e *Execution) teardown() {
	e.cancel()
	if h := e.currentHandle(); h != nil {
		h.Stop()
	}
}

func (e *Execution) teardownWithGrace(grace time.Duration) {
	e.cancel()
	if h := e.currentHandle(); h != nil {
		if gs, ok := h.(runner.GracefulStopper); ok {
			gs.StopWithGrace(grace)
			return
		}
		h.Stop()
	}
}

func (e *Execution) currentHandle() runner.Handle {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.handle
}

// usageTarget locates the attempt's processes; zero while nothing runs yet or when the runner
// cannot tell.
func (e *Execution) usageTarget() usage.Target {
	if h, ok := e.currentHandle().(interface{ UsageTarget() usage.Target }); ok {
		return h.UsageTarget()
	}
	return usage.Target{}
}

// Run executes the attempt and reports its outcome. The error is an auth error only: the agent
// must stop then; anything else fails the attempt, never the agent.
func (e *Execution) Run() (attempt.Phase, error) {
	defer e.cancel()
	paths, err := attempt.PlanPaths(e.assignment, e.config.WorkDir)
	planned := err == nil
	if planned {
		err = e.run(paths)
	}
	if h := e.currentHandle(); h != nil {
		h.Stop() // no-op when the container already ended
	}
	if e.state.Phase() == attempt.CheckpointSaved && planned {
		e.mu.Lock()
		grace := e.checkpointGrace
		deadline := e.checkpointDeadline
		e.mu.Unlock()
		uploadBudget := time.Until(deadline)
		if deadline.IsZero() || uploadBudget < 5*time.Second {
			uploadBudget = max(5*time.Second, grace/4)
		}
		ctx, cancel := context.WithTimeout(context.Background(), uploadBudget)
		e.syncForCheckpoint(ctx)
		cancel()
	}
	if e.log != nil {
		e.log.Close()
	}
	var authErr error
	switch {
	case err == nil, errors.Is(err, errStopped):
	case protocol.IsAuth(err):
		authErr = err
	case e.state.Terminal(): // stopped or shut down meanwhile; the error is a consequence
		slog.Debug("attempt error after it ended", "attempt", e.ID(), "error", err)
	default:
		slog.Error("attempt failed", "attempt", e.ID(), "error", err)
		e.state.Fail(err.Error())
	}
	if authErr == nil {
		if planned {
			e.uploadLog(paths.Log()) // before the final status, so a finished attempt has its log
		}
		authErr = e.reportFinal()
	}
	if planned && !e.config.KeepWorkDirs {
		workspace.Remove(paths)
	}
	return e.state.Phase(), authErr
}

// stoppedOr turns the error of an interrupted step into errStopped.
func (e *Execution) stoppedOr(err error) error {
	if e.ctx.Err() != nil || e.state.Terminal() {
		return errStopped
	}
	return err
}

// to moves the state; a refused move means the attempt was stopped meanwhile.
func (e *Execution) to(phase attempt.Phase) error {
	if e.state.To(phase) != nil {
		return errStopped
	}
	return nil
}

func (e *Execution) run(paths attempt.Paths) error {
	a := e.assignment
	if err := e.to(attempt.Starting); err != nil {
		return err
	}
	resp, err := e.sendWithRetry(protocol.Event{Status: protocol.StatusRunning}, 3)
	if err != nil {
		return err
	}
	if resp.Stop {
		e.state.Stop("backend refused RUNNING")
		return errStopped
	}
	e.mu.Lock()
	e.workDir = paths.Work
	e.mu.Unlock()
	e.outputDir = paths.OutputDir
	if err := workspace.Prepare(paths); err != nil {
		return err
	}
	if a.Relay != nil {
		requests, err := attempt.ToHost(a.Relay.Requests, paths.Work)
		if err != nil {
			return err
		}
		responses, err := attempt.ToHost(a.Relay.Responses, paths.Work)
		if err != nil {
			return err
		}
		e.relay = relay.New(e.backend, a.AttemptID, requests, responses)
		if err := e.relay.Prepare(); err != nil {
			return err
		}
	}
	var leases []*cache.MountLease
	defer func() {
		for _, lease := range leases {
			lease.Release()
		}
	}()
	if err := e.downloadInputs(paths, &leases); err != nil {
		return err
	}
	if err := workspace.HandOver(paths, e.runner.ContainerUser()); err != nil {
		return err
	}
	secrets, err := e.secretEnv()
	if err != nil {
		return e.stoppedOr(err)
	}
	spec, err := e.spec(paths)
	if err != nil {
		return err
	}
	spec.SecretEnv = secrets
	if e.ctx.Err() != nil {
		return errStopped
	}
	if e.log, err = os.Create(paths.Log()); err != nil {
		return err
	}
	handle, err := e.runner.Start(e.ctx, spec)
	if err != nil {
		return e.stoppedOr(err)
	}
	e.mu.Lock()
	e.handle = handle
	e.mu.Unlock()
	if e.ctx.Err() != nil { // stopped while it started
		handle.Stop()
		return errStopped
	}
	if err := e.to(attempt.Running); err != nil {
		return err
	}

	code, err := e.follow(handle)
	if err != nil {
		return err
	}
	if e.ctx.Err() != nil {
		return errStopped
	}
	if err := e.flush(true); err != nil {
		return err
	}
	if e.ctx.Err() != nil {
		return errStopped
	}
	if code != 0 {
		e.state.Fail(attempt.ExitError(code))
		return nil
	}

	if err := e.to(attempt.Uploading); err != nil {
		return err
	}
	if err := e.uploadOutputs(); err != nil {
		return err
	}
	return e.to(attempt.Succeeded)
}

func formatDownloadStage(idx, totalFiles int, filename string, downloaded, totalBytes int64) string {
	doneMB := float64(downloaded) / (1024 * 1024)
	if totalBytes > 0 {
		totalMB := float64(totalBytes) / (1024 * 1024)
		pct := min(100, int((downloaded*100)/totalBytes))
		return fmt.Sprintf("XGPU_STAGE:Downloading inputs (%d/%d %s): %.1f/%.1f MB (%d%%)", idx+1, totalFiles, filename, doneMB, totalMB, pct)
	}
	return fmt.Sprintf("XGPU_STAGE:Downloading inputs (%d/%d %s): %.1f MB", idx+1, totalFiles, filename, doneMB)
}

func (e *Execution) emitStage(line string, prog *float64) {
	if e.log != nil {
		_, _ = fmt.Fprintln(e.log, line)
	}
	ev := protocol.Event{LogLines: []string{line}, Progress: prog}
	if _, err := e.sendWithRetry(ev, 1); err != nil {
		slog.Debug("stage event send failed", "attempt", e.ID(), "error", err)
	}
}

func (e *Execution) downloadInputs(paths attempt.Paths, leases *[]*cache.MountLease) error {
	totalFiles := len(paths.Inputs)
	if totalFiles == 0 {
		return nil
	}
	// Reserve a bounded slice of the overall progress bar for large input staging so workload
	// progress takes over seamlessly once execution begins (0..0.45 for serving, 0..0.20 for batch).
	stageCap := 0.20
	if e.assignment.Relay != nil {
		stageCap = 0.45
	}
	const minProgressReportBytes int64 = 1 << 20 // 1 MiB: avoid noisy stage events for tiny config files
	reportedAny := false

	for idx, input := range paths.Inputs {
		filename := filepath.Base(input.Path)
		dlCtx := transfer.WithProgress(e.ctx, func(downloaded, totalBytes int64) {
			if totalBytes >= 0 && totalBytes < minProgressReportBytes {
				return
			}
			if totalBytes < 0 && downloaded < minProgressReportBytes {
				return
			}
			reportedAny = true
			fileFrac := 0.0
			if totalBytes > 0 {
				fileFrac = min(1.0, float64(downloaded)/float64(totalBytes))
			}
			p := ((float64(idx) + fileFrac) / float64(totalFiles)) * stageCap
			e.emitStage(formatDownloadStage(idx, totalFiles, filename, downloaded, totalBytes), &p)
		})

		cacheKey := input.SHA256
		if cacheKey == "" {
			cacheKey = input.CacheKey
		}
		if e.cache != nil && cacheKey != "" {
			lease, err := e.cache.AcquireFile(dlCtx, cacheKey, input.SHA256, func(ctx context.Context, dst string) error {
				return e.session.Download(ctx, idx, input.URL, dst)
			})
			if err != nil {
				return e.stoppedOr(err)
			}
			*leases = append(*leases, lease)
			if err := cache.Materialize(lease.Path, input.Dest); err != nil {
				return e.stoppedOr(err)
			}
			if lease.Hit {
				if info, statErr := os.Stat(lease.Path); statErr == nil && info.Size() >= minProgressReportBytes {
					reportedAny = true
					p := (float64(idx+1) / float64(totalFiles)) * stageCap
					e.emitStage(fmt.Sprintf("XGPU_STAGE:Using cached input (%d/%d): %s", idx+1, totalFiles, filename), &p)
				}
			}
			slog.Info("input materialized", "attempt", e.ID(), "path", input.Path, "cache_hit", lease.Hit)
			continue
		}
		if err := e.session.Download(dlCtx, idx, input.URL, input.Dest); err != nil {
			return e.stoppedOr(err)
		}
	}
	if reportedAny {
		p := stageCap
		e.emitStage(fmt.Sprintf("XGPU_STAGE:Inputs ready (%d files) — starting workload", totalFiles), &p)
	}
	return nil
}

func (e *Execution) spec(paths attempt.Paths) (sandbox.Spec, error) {
	a := e.assignment
	env := map[string]string{}
	for k, v := range a.Env {
		env[k] = v
	}
	env["XGPU_ATTEMPT_ID"] = strconv.FormatInt(a.AttemptID, 10)
	env["XGPU_JOB_ID"] = a.JobID
	env["XGPU_RANK"] = strconv.Itoa(a.Rank)
	env["XGPU_GROUP_SIZE"] = strconv.Itoa(a.GroupSize)
	// Where /work really is: a native runner rewrites it to the host folder, so scripts that get
	// container paths inside their arguments (python -c ARGS) can rebase them.
	env["XGPU_WORK_ROOT"] = protocol.ContainerWorkRoot
	// Cross-platform graceful stop marker written before SIGTERM/StopWithGrace so training scripts
	// on Windows and Linux can flush an emergency checkpoint cleanly.
	env["XGPU_STOP_FILE"] = protocol.ContainerWorkRoot + "/.xgpu-stop"
	if e.traceparent != "" {
		env["TRACEPARENT"] = e.traceparent
	}
	cpuCores := a.Requirements.CPUCores
	ramMB := a.Requirements.RAMMB
	var gpuUUIDs []string
	if a.Allocation != nil {
		gpuUUIDs = a.Allocation.GPUUUIDs
		if a.Allocation.CPUCores > 0 {
			cpuCores = a.Allocation.CPUCores
		}
		if a.Allocation.RAMMB > 0 {
			ramMB = a.Allocation.RAMMB
		}
	}
	spec := sandbox.Spec{
		Name:     fmt.Sprintf("xgpu-attempt-%d", a.AttemptID),
		Image:    a.Image,
		Command:  a.Command,
		Env:      env,
		Mounts:   []sandbox.Mount{{Host: paths.Work, Container: protocol.ContainerWorkRoot}},
		GPU:      a.Requirements.GPU,
		GPUUUIDs: gpuUUIDs,
		CPUCores: cpuCores,
		RAMMB:    ramMB,
		Slots:    e.slots,
		Python:   a.Python,
	}
	return spec, e.network(&spec)
}

// secretEnv resolves the job's secret_refs just before the container starts: names to the
// environment as SecretEnvName says, values never logged. A secret named like a variable the
// platform sets (XGPU_*, TRACEPARENT) is refused rather than let it override that variable.
func (e *Execution) secretEnv() (map[string]string, error) {
	a := e.assignment
	if len(a.SecretRefs) == 0 {
		return nil, nil
	}
	resolved, err := e.backend.ResolveSecrets(e.ctx, a.AttemptID)
	if err != nil {
		return nil, fmt.Errorf("resolving the job's secrets: %w", err)
	}
	env := make(map[string]string, len(resolved))
	for _, name := range a.SecretRefs {
		secret, ok := resolved[name]
		if !ok {
			return nil, fmt.Errorf("secret %q was not resolved", name)
		}
		key := protocol.SecretEnvName(name)
		if strings.HasPrefix(key, "XGPU_") || key == "TRACEPARENT" {
			return nil, fmt.Errorf("secret %q would override the platform variable %s", name, key)
		}
		env[key] = secret.Value
	}
	return env, nil
}

// network sets the container network of the attempt: the sandbox's (none), the gang network for
// a multi-node gang, or outbound internet where the operator allows it.
func (e *Execution) network(spec *sandbox.Spec) error {
	n := e.assignment.Network
	if n == nil {
		return nil
	}
	switch n.Mode {
	case "site":
		if e.config.Address == "" && n.BindAddress == "" {
			return errors.New("a multi-node gang needs the node's site address (XGPU_ADDRESS)")
		}
		spec.Network, spec.ShmSize = e.config.GangNetwork, e.config.GangShmSize
		if n.BindAddress != "" {
			spec.Env["XGPU_BIND_ADDRESS"] = n.BindAddress
		}
		// NCCL and gloo bind to the operator-configured NIC, or the backend-selected fastest fabric NIC.
		ifname := e.config.NCCLSocketIfname
		if ifname == "" {
			ifname = n.Interface
		}
		if ifname != "" {
			spec.Env["NCCL_SOCKET_IFNAME"], spec.Env["GLOO_SOCKET_IFNAME"] = ifname, ifname
		}
		return nil
	case "internet":
		// ci-runner: GitHub and package downloads. Such images write to their own home, so the
		// root stays writable and the container runs as their user (never root).
		if !e.config.AllowInternet {
			return errors.New("this node does not allow attempts with internet access (XGPU_ALLOW_INTERNET)")
		}
		user, err := sandbox.ParseUser(e.config.InternetUser)
		if err != nil {
			return err
		}
		if user.UID == 0 {
			return errors.New("XGPU_INTERNET_USER must not be root")
		}
		writable := false
		spec.Network, spec.ReadOnly, spec.User = e.config.InternetNetwork, &writable, &user
		return nil
	}
	return fmt.Errorf("unknown network mode %q", n.Mode)
}

// follow streams the container's lines into the log, the progress and the batched events,
// syncs outputs and runs the relay, until the container exits. Returns its exit code.
func (e *Execution) follow(handle runner.Handle) (int, error) {
	relayCtx, stopRelay := context.WithCancel(e.ctx)
	defer stopRelay()
	relayErr := make(chan error, 1)
	if e.relay != nil {
		go func() { relayErr <- e.relay.Run(relayCtx) }()
	}
	ticker := time.NewTicker(e.config.LogFlush)
	defer ticker.Stop()
	for lines := handle.Lines(); lines != nil; {
		select {
		case line, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			fmt.Fprintln(e.log, line)
			e.state.Remember(line)
			e.batcher.Add(line)
			if value, moved := e.parser.Feed(line); moved {
				e.batcher.SetProgress(value)
			}
		case <-ticker.C:
		case err := <-relayErr:
			if err != nil {
				return 0, err // the server token was revoked
			}
		}
		now := e.now()
		if now.Sub(e.syncedAt) >= e.config.Sync {
			e.sync()
		}
		if e.batcher.Due(now) {
			if err := e.flush(false); err != nil {
				return 0, err
			}
		}
	}
	return handle.Wait(), nil
}

// flush sends batched lines and progress: one event, or all of them at the end.
func (e *Execution) flush(final bool) error {
	for e.batcher.HasData() {
		lines, value := e.batcher.Take(e.now())
		tries := 1
		if final {
			tries = 3
		}
		resp, err := e.sendWithRetry(protocol.Event{Progress: value, LogLines: lines}, tries)
		if protocol.IsAuth(err) {
			return err
		}
		if err != nil {
			slog.Warn("could not send logs, keeping them", "attempt", e.ID(), "error", err)
			e.batcher.PutBack(lines, value)
			return nil
		}
		if resp.Stop {
			e.Stop("backend answered stop")
			return nil
		}
		if !final {
			return nil
		}
	}
	return nil
}

// orderSyncFilesManifestLast sorts checkpoint files so shards are always uploaded before
// manifest.json, enforcing the T03 commit-manifest-last protocol.
func orderSyncFilesManifestLast(files []workspace.Synced) []workspace.Synced {
	ordered := append([]workspace.Synced(nil), files...)
	sort.SliceStable(ordered, func(i, j int) bool {
		iManifest := strings.HasSuffix(ordered[i].Name, "/manifest.json") || ordered[i].Name == "manifest.json"
		jManifest := strings.HasSuffix(ordered[j].Name, "/manifest.json") || ordered[j].Name == "manifest.json"
		if iManifest != jManifest {
			return !iManifest
		}
		return ordered[i].Name < ordered[j].Name
	})
	return ordered
}

// sync uploads new or changed files of outputs.sync_dirs while the container runs (e.g.
// checkpoints, so a restarted gang resumes from them). Failures are retried at the next sync.
func (e *Execution) sync() {
	e.syncedAt = e.now()
	o := e.assignment.Outputs
	if len(o.SyncDirs) == 0 || e.outputDir == "" || !e.session.HasUpload() {
		return
	}
	files := orderSyncFilesManifestLast(
		workspace.SettledFiles(e.outputDir, o.SyncDirs, e.uploaded, time.Now().Add(-e.config.SyncSettle)),
	)
	for _, f := range files {
		if err := e.session.Upload(e.ctx, o.Prefix+f.Name, f.Path); err != nil {
			slog.Warn("sync failed, retrying later", "attempt", e.ID(), "file", f.Name, "error", err)
			return
		}
		e.uploaded[f.Name] = f.Stamp
	}
	if len(files) > 0 {
		slog.Info("synced files", "attempt", e.ID(), "count", len(files))
	}
}

// syncForCheckpoint flushes all sync_dirs immediately after container stop (ignoring SyncSettle)
// so newly written checkpoint shards and manifest.json (last) are persisted before reporting
// CHECKPOINT_SAVED (T03 + T04).
func (e *Execution) syncForCheckpoint(ctx context.Context) {
	o := e.assignment.Outputs
	if len(o.SyncDirs) == 0 || e.outputDir == "" || !e.session.HasUpload() {
		return
	}
	files := orderSyncFilesManifestLast(
		workspace.SettledFiles(e.outputDir, o.SyncDirs, e.uploaded, time.Now().Add(time.Hour)),
	)
	for _, f := range files {
		if err := e.session.Upload(ctx, o.Prefix+f.Name, f.Path); err != nil {
			slog.Warn("checkpoint sync upload failed", "attempt", e.ID(), "file", f.Name, "error", err)
			return
		}
		e.uploaded[f.Name] = f.Stamp
	}
	if len(files) > 0 {
		slog.Info("flushed checkpoint files", "attempt", e.ID(), "count", len(files))
	}
}

// uploadOutputs sends what the container left in outputs.local_dir; what a sync already
// uploaded unchanged is not sent again.
func (e *Execution) uploadOutputs() error {
	if e.outputDir == "" {
		return nil
	}
	o := e.assignment.Outputs
	var files []workspace.File
	for _, f := range workspace.OutputFiles(e.outputDir) {
		if stamp, err := workspace.StampOf(f.Path); err != nil || e.uploaded[f.Name] != stamp {
			files = append(files, f)
		}
	}
	if len(files) > 0 && !e.session.HasUpload() {
		return errors.New("container produced outputs but the assignment has no upload target")
	}
	for _, f := range files {
		if err := e.session.Upload(e.ctx, o.Prefix+f.Name, f.Path); err != nil {
			return e.stoppedOr(err)
		}
	}
	slog.Info("uploaded outputs", "attempt", e.ID(), "count", len(files))
	return nil
}

// uploadLog sends the full container output to object storage (the backend keeps a tail). Best
// effort, and not for a stopped attempt, whose task already belongs to another one.
func (e *Execution) uploadLog(path string) {
	if !e.session.HasLogUpload() || e.state.StopRequested() {
		return
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := e.session.PutLog(ctx, path); err != nil {
		slog.Warn("full log not uploaded", "attempt", e.ID(), "error", err)
	}
}

func (e *Execution) reportFinal() error {
	event := e.state.FinalEvent()
	if event == nil {
		return nil
	}
	resp, err := e.sendWithRetry(*event, e.finalTries)
	if protocol.IsAuth(err) {
		return err
	}
	if err != nil {
		slog.Error("final status lost; the backend will time out the lease", "attempt", e.ID(), "error", err)
		return nil
	}
	slog.Info("reported", "attempt", e.ID(), "status", event.Status, "accepted", resp.Accepted)
	return nil
}

// sendWithRetry sends an event, retrying failed calls with a growing delay (not auth errors).
// Events are sent even after a stop (a shutdown still reports FAILED), so not under e.ctx.
func (e *Execution) sendWithRetry(event protocol.Event, tries int) (protocol.EventResponse, error) {
	ctx := protocol.WithTraceparent(context.Background(), e.traceparent)
	for try := 1; ; try++ {
		resp, err := e.backend.SendEvent(ctx, e.ID(), event)
		if err == nil || protocol.IsAuth(err) || try >= tries {
			return resp, err
		}
		delay := min(30*time.Second, e.retryDelay<<(try-1))
		slog.Warn("event failed, retrying", "attempt", e.ID(), "error", err, "in", delay)
		time.Sleep(delay)
	}
}
