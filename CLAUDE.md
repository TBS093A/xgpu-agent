# xgpu-agent

This is the xgpu node agent: a single static Go binary (`agent/`, standard library only). It pulls
work from the backend (`TBS093A/xgpu-backend`, `/agent/v1`) over a heartbeat and runs each
attempt in a sandboxed container. `images/` holds the workload images (Blender, ffmpeg,
gltf-preview in Rust, inference). README "Code layout" maps every package.

## Rules

1. **Pure core, thin I/O.** `protocol`, `progress`, `attempt`, `slots` and `sandbox` are pure and
   unit-tested without docker or a network. I/O lives in `runner`, `transfer`, `workspace`,
   `relay` and `sysinfo`. Orchestration is in `agent`, and wiring is in `cmd/xgpu-agent`. Do not
   put I/O into a pure package.
2. **One place for each rule.**
   - The wire protocol (messages, defaults, limits) lives only in `internal/protocol`. A change
     there must match `application_v2/xgpu/agent/` in xgpu-backend.
   - `sandbox` is the only code that builds `docker run`.
3. **The sandbox is the security boundary.** Untrusted work runs with a read-only root, no network
   (unless the node opts in with `XGPU_ALLOW_INTERNET`), a non-root user, dropped capabilities and
   resource limits. Never weaken a default to make a workload work. Extend `sandbox.Policy`
   explicitly, with a test.
4. **Secrets never hit argv or logs.** Attempt secrets reach containers as `-e NAME`, and the value
   comes from the environment. Names that would override `XGPU_*` or `TRACEPARENT` fail the attempt.
5. **Files only through presigned URLs** (`transfer`). Never hold storage credentials on a node.
6. **Standard library only** in `agent/`. A dependency needs a strong reason, stated in the PR.
7. **Tests with every change.** Use table tests for the pure packages and fakes of the backend,
   docker and storage for `agent`. The `runner` tests use real `busybox` and skip without docker.
   `agent/e2e` covers the full path (CI only).

## Commands

```bash
cd agent
gofmt -l .                 # must print nothing (CI)
go vet ./...
go test -race -count=1 ./...
go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -1
go build ./cmd/xgpu-agent
```

## Workflow

- `ci-gate.py`, `build-pr-comment.py` and `ci-shared.py` come from
  [TBS093A/xgpu-ci](https://github.com/TBS093A/xgpu-ci), pinned in `.github/ci-shared.lock`.
  Never edit them here: the `shared-ci` check fails on that. Change them in xgpu-ci, then run
  `python3 ci-shared.py update <commit>`. This repository's rows of the PR comment table are in
  `.github/ci-gates.json`.
- Branch from `develop` (`feat/…`, `fix/…`, `chore/…`). PRs target `develop`, and commits follow
  Conventional Commits with a scope.
- `pre-merge` is the gate. It runs CI policy, gitleaks, Trivy fs, lint (ruff on the remaining
  Python, gofmt and go vet), and `go test -race` with cross-compiled binaries. Total statement
  coverage of `agent/` must stay at or above `COVERAGE_MIN` in that job; a change that lowers
  coverage adds tests, and lowering the floor needs a reason in the PR. `agent.yml`,
  `agent-e2e.yml` and `gltf-preview.yml` cover the images and the end-to-end run against the
  backend image.
- A protocol change lands in xgpu-backend and here together, and the backend stays compatible
  with the released agent until nodes are upgraded.
- The PR description says what changed and why it was done this way. `/review` runs the
  `reviewer` subagent on the diff.
