#!/usr/bin/env bash
# Installs (or upgrades) the xgpu node agent as a systemd service and pre-installs all workload
# dependencies (Docker images in docker mode, or managed Python + PyTorch + AI packages and optional
# native tools in native mode). Run as root from a checkout:
#
#   sudo deploy/install.sh                          # install / upgrade + bootstrap all workload deps
#   sudo deploy/install.sh --token <server token> --backend https://api.example.com
#   sudo deploy/install.sh --runner native --install-system-tools
#   sudo deploy/install.sh --binary ./xgpu-agent-linux-amd64   # a release binary instead of a build
#   sudo deploy/install.sh --all-images             # docker: also pull photogrammetry & ci-runner images
#   sudo deploy/install.sh --skip-deps              # skip dependency pre-installation
#
# Layout: the static binary in /opt/xgpu-agent/bin, settings in /etc/xgpu-agent/agent.env (mode 640),
# attempt directories & Python runtimes in /var/lib/xgpu-agent, service user xgpu-agent.
set -euo pipefail

PREFIX=/opt/xgpu-agent
CONFIG_DIR=/etc/xgpu-agent
ENV_FILE=$CONFIG_DIR/agent.env
WORK_DIR=/var/lib/xgpu-agent
UNIT=/etc/systemd/system/xgpu-agent.service
SERVICE_USER=xgpu-agent
SRC=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BINARY=""
TOKEN=""
BACKEND=""
RUNNER=""
PYTHON_VERSION="3.12"
START=1
INSTALL_DEPS=1
ALL_IMAGES=0
INSTALL_SYSTEM_TOOLS=0

usage() { sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'; exit "${1:-0}"; }
log() { printf '\033[1m==>\033[0m %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
  case $1 in
    --token) TOKEN=$2; shift 2 ;;
    --backend) BACKEND=$2; shift 2 ;;
    --binary) BINARY=$2; shift 2 ;;
    --runner) RUNNER=$2; shift 2 ;;
    --python) PYTHON_VERSION=$2; shift 2 ;;
    --all-images) ALL_IMAGES=1; shift ;;
    --install-system-tools) INSTALL_SYSTEM_TOOLS=1; shift ;;
    --skip-deps) INSTALL_DEPS=0; shift ;;
    --no-start) START=0; shift ;;
    -h|--help) usage ;;
    *) usage 1 ;;
  esac
done

[[ $EUID -eq 0 ]] || die "run as root (sudo $0)"
command -v systemctl >/dev/null || die "systemd is required"

if [[ -z $RUNNER ]]; then
  if command -v docker >/dev/null; then
    RUNNER=docker
  else
    RUNNER=native
  fi
fi
case $RUNNER in
  docker|native|auto) ;;
  *) die "--runner must be docker, native, or auto (got $RUNNER)" ;;
esac

EFFECTIVE_RUNNER=$RUNNER
if [[ $EFFECTIVE_RUNNER == "auto" ]]; then
  if command -v docker >/dev/null; then
    EFFECTIVE_RUNNER=docker
  else
    EFFECTIVE_RUNNER=native
  fi
fi

if [[ $EFFECTIVE_RUNNER == "docker" ]]; then
  command -v docker >/dev/null || die "docker is required for --runner docker (or pass --runner native)"
fi

if command -v nvidia-smi >/dev/null; then
  if [[ $EFFECTIVE_RUNNER == "docker" ]] && ! docker info --format '{{json .Runtimes}}' | grep -q nvidia; then
    log "warning: NVIDIA GPU found but docker has no nvidia runtime; install the NVIDIA Container Toolkit (see README)"
  fi
else
  log "no nvidia-smi: the node will run CPU jobs only (XGPU_GPUS=auto)"
fi

log "service user $SERVICE_USER"
if ! id "$SERVICE_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$WORK_DIR" --no-create-home --shell /usr/sbin/nologin "$SERVICE_USER"
fi
if getent group docker >/dev/null 2>&1; then
  usermod -aG docker "$SERVICE_USER"
fi
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$WORK_DIR"

log "agent binary $PREFIX/bin/xgpu-agent"
if [[ -z $BINARY ]]; then  # build the static binary: with a local Go, else in the golang image
  BINARY=$(mktemp)
  trap 'rm -f "$BINARY"' EXIT
  VERSION=$(git -C "$SRC" describe --tags --always 2>/dev/null || echo dev)
  if command -v go >/dev/null; then
    (cd "$SRC/agent" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$BINARY" ./cmd/xgpu-agent)
  elif command -v docker >/dev/null; then
    docker run --rm -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false -v "$SRC/agent:/src:ro" -v "$(dirname "$BINARY"):/out" -w /src \
      golang:1.25 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "/out/$(basename "$BINARY")" ./cmd/xgpu-agent
  else
    die "install Go or pass --binary <path-to-xgpu-agent> when docker is not available"
  fi
fi
"$BINARY" --version >/dev/null || die "$BINARY is not a working xgpu-agent binary"
install -d -m 0755 "$PREFIX/bin"
install -m 0755 "$BINARY" "$PREFIX/bin/xgpu-agent.new"
mv -f "$PREFIX/bin/xgpu-agent.new" "$PREFIX/bin/xgpu-agent"  # atomic: a running agent keeps its file

log "settings $ENV_FILE"
install -d -m 0750 -o root -g "$SERVICE_USER" "$CONFIG_DIR"
if [[ ! -f $ENV_FILE ]]; then
  install -m 0640 -o root -g "$SERVICE_USER" "$SRC/.env.example" "$ENV_FILE"
fi
set_var() {  # set_var NAME VALUE: replace or append NAME=VALUE in the env file
  local tmp
  tmp=$(mktemp)
  grep -v "^$1=" "$ENV_FILE" > "$tmp" || true
  printf '%s=%s\n' "$1" "$2" >> "$tmp"
  install -m 0640 -o root -g "$SERVICE_USER" "$tmp" "$ENV_FILE"
  rm -f "$tmp"
}
set_var XGPU_RUNNER "$RUNNER"
[[ -n $TOKEN ]] && set_var XGPU_SERVER_TOKEN "$TOKEN"
[[ -n $BACKEND ]] && set_var XGPU_BACKEND_URL "$BACKEND"

install_native_system_tools() {
  log "installing optional native 3D/media tools (ffmpeg, blender)"
  if command -v apt-get >/dev/null; then
    apt-get update && apt-get install -y --no-install-recommends ffmpeg blender || log "warning: apt-get system tools install failed"
  elif command -v dnf >/dev/null; then
    dnf install -y ffmpeg blender || log "warning: dnf system tools install failed"
  elif command -v pacman >/dev/null; then
    pacman -Sy --noconfirm --needed ffmpeg blender || log "warning: pacman system tools install failed"
  else
    log "warning: unsupported package manager; install ffmpeg and blender manually if needed"
  fi
}

if [[ $INSTALL_DEPS -eq 1 ]]; then
  if [[ $EFFECTIVE_RUNNER == "native" && $INSTALL_SYSTEM_TOOLS -eq 1 ]]; then
    install_native_system_tools
  fi
  log "bootstrapping workload dependencies (runner=$EFFECTIVE_RUNNER)"
  BOOTSTRAP_ARGS=(bootstrap --runner "$EFFECTIVE_RUNNER" --work-dir "$WORK_DIR" --python "$PYTHON_VERSION")
  [[ $ALL_IMAGES -eq 1 ]] && BOOTSTRAP_ARGS+=(--all-images)
  if command -v runuser >/dev/null; then
    runuser -u "$SERVICE_USER" -- "$PREFIX/bin/xgpu-agent" "${BOOTSTRAP_ARGS[@]}"
  else
    su -s /bin/sh "$SERVICE_USER" -c "$(printf '%q ' "$PREFIX/bin/xgpu-agent" "${BOOTSTRAP_ARGS[@]}")"
  fi
fi

log "systemd unit $UNIT"
install -m 0644 "$SRC/deploy/xgpu-agent.service" "$UNIT"
systemctl daemon-reload
systemctl enable xgpu-agent.service >/dev/null

if grep -qE '^XGPU_SERVER_TOKEN=.+' "$ENV_FILE"; then
  if [[ $START -eq 1 ]]; then
    log "starting xgpu-agent"
    systemctl restart xgpu-agent.service
    systemctl --no-pager --lines=5 status xgpu-agent.service || true
  fi
else
  log "set XGPU_BACKEND_URL and XGPU_SERVER_TOKEN in $ENV_FILE, then: systemctl start xgpu-agent"
fi
