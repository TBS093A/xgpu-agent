# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Fixed
- **windows:** replace mutually exclusive DETACHED_PROCESS|CREATE_NO_WINDOW with CREATE_NEW_PROCESS_GROUP|CREATE_NO_WINDOW (#64)

## [v0.20.2] - 2026-12-30

### Fixed
- **updater:** use PowerShell silent NSIS launcher with live desktop path discovery on Windows (#63)

## [v0.20.1] - 2026-12-30

### Security
- **security:** add SECURITY.md, CODEOWNERS, Dependabot, and SLSA/Cosign release attestations (#56)

## [v0.20.0] - 2026-12-30

### Added
- **updater:** write xgpu-agent.release marker, stamp release semver, and support remote desktop_upgrade (#55)

## [v0.19.2] - 2026-12-30

### Other
- **license:** relicense to GNU AGPL-3.0 (#54)

## [v0.19.1] - 2026-12-29

### Fixed
- **runner:** execute POSIX sh -c workload scripts natively on Windows (photogrammetry COLMAP) (#53)

## [v0.19.0] - 2026-12-29

### Added
- **agent:** verified remote self-upgrade (agent_upgrade) & COLMAP installer (#52)

## [v0.18.0] - 2026-12-29

### Added
- **agent:** stream real-time MinIO download progress (XGPU_STAGE + Progress) for multi-MB model inputs (#51)

## [v0.17.0] - 2026-12-29

### Added
- **runner:** advertise native model-quantize workload capability (#50)

## [v0.16.0] - 2026-12-29

### Added
- **runner:** add SHA-256-verified llama-cpp remote installer with CUDA runtime companion (#49)

## [v0.15.0] - 2026-12-21

### Added
- **runner:** add remote install_tools for Blender & FFmpeg + OS path discovery (#48)

## [v0.14.1] - 2026-12-21

### Fixed
- **runner:** terminate full process tree on native workload cancellation (#47)

## [v0.14.0] - 2026-12-19

### Added
- **agent:** auto-discover host NICs, link speeds, and gang fabric binding (#46)

## [v0.13.1] - 2026-12-19

### Fixed
- **pyenv:** include torchvision==0.20.1 and torchaudio==2.5.1 in default AI runtime lockstep (#45)

## [v0.13.0] - 2026-12-18

### Added
- **transfer,pyenv:** resumable multi-GB downloads without 10m ceiling, Windows cache eviction fix & transformers 5.5 (#44)

## [v0.12.0] - 2026-12-18

### Added
- **cache:** persist ArtifactCache across restarts and hardlink cached model inputs (#43)

## [v0.11.0] - 2026-12-18

### Added
- **installer:** add xgpu-agent bootstrap and pre-install all workload dependencies (#42)

## [v0.10.0] - 2026-12-17

### Added
- **agent:** support remote runtime, image, and tool provisioning directives (#41)

## [v0.9.0] - 2026-12-17

### Added
- **runner,agent:** honor checkpoint grace window via StopWithGrace, XGPU_STOP_FILE, and native torchrun (#40)

## [v0.8.0] - 2026-12-17

### Added
- **images,runner:** publish workload images to GHCR, add DPO deps, and harden native runner (#39)

## [v0.7.0] - 2026-12-17

### Added
- **agent:** report each running attempt's CPU, RAM and GPU memory in the heartbeat (#34)

## [v0.6.2] - 2026-12-17

### Other
- Merge pull request #35 from TBS093A/chore/ai-workflow
- **ci:** take the gate scripts from TBS093A/xgpu-ci (d0849f63) (#36)
- Merge pull request #37 from TBS093A/ci/go-coverage
- **tests:** report Go coverage and keep it above a floor
- **ai:** let the reviewer navigate with rag-local
- remove the legacy Jenkins render scripts; CLAUDE.md and reviewer

## [v0.6.1] - 2026-12-11

### Fixed
- **transfer:** retry renaming a download another process briefly holds

### Other
- Merge pull request #33 from TBS093A/fix/windows-rename-retry

## [v0.6.0] - 2026-12-11

### Added
- **agent:** report its version and runner on registration

### Other
- Merge pull request #32 from TBS093A/feat/report-agent-version

## [v0.5.0] - 2026-12-11

### Added
- **native:** build each AI job's Python with uv instead of needing a host Python

### Other
- Merge pull request #31 from TBS093A/feat/native-python-env

## [v0.4.2] - 2026-12-11

### Fixed
- **native:** offer only capabilities whose host tool exists; ignore the Store python alias

### Other
- Merge pull request #30 from TBS093A/fix/native-capabilities-need-tools
