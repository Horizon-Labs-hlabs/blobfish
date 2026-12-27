# Changelog

All notable changes to blobfish are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), versions follow
[Semantic Versioning](https://semver.org/) (before 1.0, minor versions may contain breaking changes).

## [Unreleased]

## [0.1.10] – 2026-12-27

### Security
- Failed logins by strangers can no longer lock out a user in a browser that has logged in before (signed device
  cookie, separate counter). Previously anybody who knew the username could block all logins for up to 15 minutes at a
  time. The second factor has its own counter.
- IPv6 clients are throttled per /64 network instead of per address.
- `BLOBFISH_APP_UID`/`BLOBFISH_APP_GID` out of range are rejected (`4294967296` would have become root), redirects only
  accept paths of blobfish itself.
- CI runs golangci-lint including gosec.

## [0.1.9] – 2026-12-25

### Security
- Base image Alpine 3.25.1 with patched `busybox` and `krb5-libs`: fixes 12 known vulnerabilities in the 0.1.8 image
  (3 high: CVE-2026-124747, CVE-2026-137717, CVE-2026-144713). blobfish's own code was not affected.
- New daily workflow `image-scan` scans the published image. So far only freshly built images were scanned, so an
  outdated release went unnoticed.
- CI and release workflows no longer keep the GitHub token in the checkout (`persist-credentials: false`).
- Screenshot tool (development only, not part of the image): `gobwas/ws` 1.6.0 (GO-2026-7150, not reachable).
  CI now also runs govulncheck on this module.

### Changed
- Dependencies: AWS SDK for Go (`s3` 1.118.1, `smithy-go` 1.29.0), `golang.org/x/crypto` 0.61.0; Syft 1.58.0 for the SBOM.

## [0.1.8] – 2026-12-13

> Back up `/data` before updating: the database schema changes, and older versions cannot open the updated database.

### Added
- Jobs can be cloned from the job list and the job page. The new-job form opens prefilled; nothing is stored until it
  is saved, and the new job gets its own snapshots.

### Changed
- Clearer job overview: source and retention are shown below the job name, long names wrap at word boundaries, schedule and next
  run share a column, and on narrow screens each job becomes a block.

### Fixed
- A new job could get the ID of a previously deleted job. With the same source it took over the kept snapshots of the
  deleted job and applied its own retention rules to them. Job IDs are no longer reused (database schema 3).
- The job overview left out hourly retention rules; unused rules are no longer listed as "0".

## [0.1.7] – 2026-12-13

### Security
- Built with Go 1.27.5, which fixes six denial-of-service and connection-pooling vulnerabilities in the standard
  library (GO-2026-7037, -7038, -7039, -7049, -7051, -7052).
- `golang.org/x/net` 0.64.0 (GO-2026-7051, GO-2026-7052).
- Base image Alpine 3.25; `smithy-go` 1.28.13.
- CI and release: GitHub Actions are pinned to commit hashes, Trivy, Syft and govulncheck to fixed versions. Trivy and
  Syft scan an exported image archive and no longer get the Docker socket.

## [0.1.6] – 2026-12-04

### Fixed
- Interrupted S3 transfers (connection reset, HTTP/2 stream cancelled by a load balancer) are
  resumed from the last byte received (ranged GET pinned with If-Match, MD5 still verified over
  the whole object) instead of leaving the object out of the snapshot.
- S3 connections use HTTP/1.1: with HTTP/2 one reset connection broke many parallel transfers.
- "New data written to repository" was always 0 B (kopia's upload counter was not wired).

### Changed
- Objects changed in the bucket while a backup runs (HTTP 412) are reported as such, counted
  separately and explained on the run page; they are backed up by the next run.

## [0.1.5] – 2026-12-03

### Added
- Repository page shows the cleanup state: last full maintenance, data no snapshot references
  (left by cancelled or running backups) and data of expired snapshots awaiting release.
- Cancelled backups explain in the run log what happens to already transferred data.

### Fixed
- kopia's mid-upload checkpoints (backups running longer than 45 min) applied the stored
  retention policy on their own, bypassing the protection period and the shrink guard. The
  repository policy now keeps everything; only blobfish expires snapshots, with the job's rules.
- Checkpoints of interrupted runs are removed as soon as a newer complete snapshot exists
  instead of being kept for the protection period.

## [0.1.4] – 2026-12-03

### Fixed
- Overloaded S3 endpoints (503 SlowDown / ServiceUnavailable on many parallel requests) made
  backups fail with "retry quota exceeded": the SDK's client-wide retry quota is gone, requests
  are retried up to 10 times with exponential backoff (max. 30 s).
- Objects whose metadata (HEAD/tags) could not be read kept empty metadata in all later snapshots;
  they are now flagged, counted as a warning and re-read on the next run.

## [0.1.3] – 2026-12-03

### Added
- Apache-2.0 license, NOTICE, contributing guide, code of conduct, issue/PR templates.
- English README (German version: README.de.md), screenshots.
- Dependabot for Go modules, base images and GitHub Actions (replaces Renovate config).
- Release bundle additionally contains README.de.md, LICENSE, NOTICE and CHANGELOG.md.

### Changed
- Go module path is now `github.com/Horizon-Labs-hlabs/blobfish`.

### Fixed
- Navigation still clipped "Einstellungen" at ~1440 px; short labels now below 1500 px.
- Emoji file/folder icons rendered as empty boxes without an emoji font; replaced by SVG icons.
- Dashboard values (sizes, free space) no longer wrap mid-value.

## [0.1.2] – 2026-12-03

### Added
- NFS diagnostics: failed mounts are logged with details; typical `mount.nfs` errors
  (missing kernel module, LXC/AppArmor, access denied, unreachable server, wrong version)
  are translated into concrete fixes; the GUI warns when the host kernel has no NFS4.

## [0.1.1] – 2026-12-03

### Fixed
- Header pushed user/logout off-screen on smaller windows; short navigation labels below 1250 px.
- Spacing of stacked forms and messages, separate danger zones for deletions.
- Bucket selection and registered-bucket table (saves on checkbox change).
- Sharper anti-aliased logo in dark mode.

## [0.1.0] – 2026-12-03

First public release.

### Added
- Backups of S3 buckets/prefixes into an encrypted, deduplicated kopia repository on NFSv4 or a
  local volume; incremental without re-downloading unchanged objects.
- Folder-level restore into any enabled bucket/prefix with dry run, conflict modes and SHA-256
  verification; tar.gz export and single-object download.
- Web UI: S3 connections and buckets (source/target), repositories with recovery kit, jobs with
  cron and GFS retention, snapshot browser, run history, verification and maintenance.
- Data-loss protection: completeness check, shrink guard, deletion protection period, password
  re-authentication for destructive actions, configuration backup into every repository.
- Alerting via webhook and e-mail, watchdog for missed backups, `/healthz/backups`.
- Security: AES-256-GCM repository encryption, XChaCha20-Poly1305 sealed secrets, Argon2id,
  optional TOTP, CSRF protection, strict CSP, HTTPS, non-root app with privilege-separated mount helper.
- Releases: multi-arch images (amd64/arm64) on GHCR, cosign signatures, provenance and SBOM.

[Unreleased]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.10...HEAD
[0.1.10]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.9...v0.1.10
[0.1.9]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.8...v0.1.9
[0.1.8]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.7...v0.1.8
[0.1.7]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.6...v0.1.7
[0.1.6]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.5...v0.1.6
[0.1.5]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.4...v0.1.5
[0.1.4]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.3...v0.1.4
[0.1.3]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/Horizon-Labs-hlabs/blobfish/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Horizon-Labs-hlabs/blobfish/releases/tag/v0.1.0
