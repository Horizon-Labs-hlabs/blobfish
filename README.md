<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/blobfish-logo-dark.png">
    <img src="docs/assets/blobfish-logo.png" alt="blobfish – Backup for S3" width="520">
  </picture>
</p>

<h3 align="center">Encrypted, deduplicated backups for S3 buckets — with folder-level restore.</h3>

<p align="center">
  Self-hosted · one Docker container · web UI · NFS or local repository · built on <a href="https://kopia.io">kopia</a>
</p>

<p align="center">
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/Horizon-Labs-hlabs/blobfish/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/releases"><img alt="Latest release" src="https://img.shields.io/github/v/release/Horizon-Labs-hlabs/blobfish?sort=semver"></a>
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/pkgs/container/blobfish"><img alt="Container image on GHCR" src="https://img.shields.io/badge/image-ghcr.io-2496ED?logo=docker&logoColor=white"></a>
  <img alt="Platforms" src="https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-555">
  <img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/Horizon-Labs-hlabs/blobfish">
</p>

<p align="center">
  <a href="https://hlabs.biz/blobfish.html"><b>Website</b></a> ·
  <a href="#quick-start"><b>Quick start</b></a> ·
  <a href="docs/deployment.md"><b>Deployment guide</b></a> ·
  <a href="https://github.com/Horizon-Labs-hlabs/blobfish/releases"><b>Releases</b></a> ·
  <a href="README.de.md"><b>🇩🇪 Deutsch</b></a>
</p>

![blobfish dashboard](docs/assets/screenshots/dashboard.png)

## What is blobfish?

**blobfish** backs up S3 buckets — from AWS S3 or any S3-compatible object storage — into an
**encrypted, deduplicated repository on NFS or a local volume**, and restores them reliably:
whole buckets, single folders (prefixes) or individual objects, into the original or any other bucket.

S3 versioning and replication protect against a lot, but not against everything: a wrong lifecycle
rule, leaked credentials or an account-level incident hit those copies, too. blobfish keeps an
**independent, versioned copy outside your object storage**, with a web UI that turns a restore into
a few clicks.

> ℹ️ The web interface is currently in **German**; an English UI is planned. Configuration,
> logs and the CLI are language-neutral.

## Highlights

- 🧠 **Deduplication across everything** – identical data is stored once across objects, buckets, jobs and snapshots (content-defined chunking).
- ⚡ **Incremental without downloading** – unchanged objects (size, timestamp, ETag) are carried over from the previous snapshot, saving time and egress costs.
- 📂 **Folder-level restore** – browse snapshots and restore a prefix or single objects into any enabled bucket, with dry run, conflict modes and SHA-256 verification — or download them as `.tar.gz`.
- 🔐 **Encrypted before it leaves the host** – AES-256-GCM with per-content keys, Reed-Solomon error correction against bit rot.
- 🛡️ **Guards against data loss** – completeness check, *shrink guard* against empty or truncated sources, a deletion-protection period for recent snapshots, scheduled verification.
- 🔔 **Alerting** – webhook (Slack, Mattermost, Discord, …) and e-mail on failures, warnings and missed backups; `/healthz/backups` for uptime monitors.
- 🗓️ **Jobs & retention** – prefixes, include/exclude patterns, cron schedules, GFS retention (latest/hourly/daily/weekly/monthly/yearly).
- 🔓 **No lock-in** – the repository is a standard kopia repository: you can restore with the plain `kopia` CLI, even without blobfish.
- 📦 **Simple to run** – one container for amd64 and arm64, signed images with SBOM, NFSv4 mounting straight from the UI.

## Screenshots

| Snapshot browser | Folder-level restore |
|---|---|
| ![Snapshot browser](docs/assets/screenshots/snapshot-browser.png) | ![Restore dialog](docs/assets/screenshots/restore.png) |
| **Dark mode** | **Backup job with retention** |
| ![Dashboard in dark mode](docs/assets/screenshots/dashboard-dark.png) | ![Backup job](docs/assets/screenshots/job.png) |

## Quick start

Requirements: Linux with Docker Engine ≥ 24 and Docker Compose v2. For NFS repositories the
Docker host kernel needs the NFS client (`sudo modprobe -a nfs nfsv4`).

```bash
mkdir -p /opt/blobfish && cd /opt/blobfish
curl -fsSLO https://github.com/Horizon-Labs-hlabs/blobfish/releases/latest/download/docker-compose.yml
docker compose pull
docker compose run --rm blobfish key init   # creates the master key – put the printed key into your password manager!
docker compose up -d
docker compose logs blobfish | grep -E "setup token|cert_sha256"
```

Open `https://<host>:8443`, compare the certificate fingerprint with `cert_sha256`, enter the setup
token and create the admin account. Then:

1. **S3 connections** → add a connection → test → register buckets as *backup source* and/or *restore target*.
2. **Repositories** → mount an NFS share (or use a local directory) → **download the recovery kit** and keep it offline.
3. **Backup jobs** → create a job → *back up now*.
4. **Snapshots & restore** → open a snapshot → select folders/objects → restore.

> ⚠️ Keep the master key (`docker compose exec blobfish blobfish key show`) and every repository's
> recovery kit safe and **separate from the backups**. Without the repository password from the kit,
> a restore after losing `/data` is impossible.

Full guide (NFS export, least-privilege S3 policies, TLS / reverse proxy, hardening):
[docs/deployment.md](docs/deployment.md).

## How it works

```
            ┌──────────────── container ──────────────────────────────────────┐
 browser ──▶│ blobfish serve (UID 10001, no capabilities)                     │
  HTTPS     │  ├─ web UI (Go templates, own JS, strict CSP)                   │
            │  ├─ job runner + scheduler (cron, catch-up, per-repo locks)     │
            │  ├─ secret store (SQLite, XChaCha20-Poly1305, Argon2id)         │
            │  ├─ engine: S3 ⇄ kopia (dedup, AES-256-GCM, zstd, ECC)         │──▶ S3 (source / target)
            │  └─ unix socket ─▶ mount helper (root, NFS mount/umount only)   │──▶ NFSv4 repository
            └─────────────────────────────────────────────────────────────────┘
```

- An S3 bucket/prefix is presented to kopia as a file tree (lossless key encoding, per-folder
  metadata sidecar with Content-Type, user metadata and tags). kopia splits objects with
  **content-defined chunking** (BUZHASH), deduplicates chunks via keyed hashes — so dedup works
  despite encryption — compresses them with **zstd** and stores them in ~20 MB pack files, which is
  NFS friendly.
- Unchanged objects are recognised by size, timestamp and ETag and are **not downloaded again**.
- Retention follows a GFS scheme per job; space is reclaimed by kopia's full maintenance with its
  safety margins — only data no snapshot references any more is deleted.
- Restores read through kopia (authenticated decryption) and upload with **per-part SHA-256
  checksums** verified by the S3 server; optionally every object is read back and compared.
- After every backup blobfish stores a copy of its own configuration in the repository, so a new
  instance can be rebuilt from *repository + recovery kit + master key*.

| Package | Responsibility |
|---|---|
| `internal/s3fs` | presents a bucket/prefix as a file tree for kopia; lossless name encoding, metadata sidecar |
| `internal/engine` | backup, restore (S3 / tar.gz), browse, verification, maintenance, statistics |
| `internal/repo` | wrapper around the kopia library (create/connect/open repositories, policies) |
| `internal/s3x` | S3 client (aws-sdk-go-v2), multipart upload with SHA-256 or MD5 checksums |
| `internal/mount` | privileged NFS mount helper with allow-list, and its client |
| `internal/secrets`, `internal/auth` | envelope encryption, Argon2id, TOTP, sessions, throttling |
| `internal/app`, `internal/web` | runner/scheduler and web interface |

## Data safety

| Requirement | How blobfish handles it |
|---|---|
| No silently incomplete backups | listed vs. stored objects are compared after every run; warnings, alerts, missed-backup watchdog, `/healthz/backups` |
| Detect corrupted snapshots | scheduled verification (all snapshots + a configurable share read in full), Reed-Solomon ECC, alert on failure or overdue checks |
| Restorable after years | open kopia format, recovery kit, configuration backup in the repository, tested restore with the plain `kopia` CLI |
| Faulty S3 connections must not cause damage | never writes to sources; `If-Match`, length and MD5 checks; shrink guard against empty or truncated listings |
| Keys must not get lost | mandatory recovery kit, master-key backup confirmation, automatic configuration backup |
| No one-shot wipe of production *and* backups | read-only source credentials, no delete function in the UI, protection period for recent snapshots, password re-auth for destructive actions; against host compromise: immutable NAS snapshots ([threat model](SECURITY.md)) |

Every release is gated by unit tests, S3 integration tests, a full web-UI journey (incl. NFS) and an
automated **disaster-recovery test** that rebuilds an instance from the repository alone.

## Security

- **Backup data:** kopia format v3, AES-256-GCM with per-content keys (HMAC-SHA256), BLAKE3-256, Reed-Solomon ECC; 256-bit random repository password.
- **Stored secrets** (S3 keys, repository passwords, TOTP, notification credentials): XChaCha20-Poly1305 bound to table/column/row. The master key lives in a root-only volume and is handed to the app via a pipe — or is derived from a passphrase with Argon2id (`BLOBFISH_KEY_MODE=passphrase`, unlock after every start).
- **Login & web:** Argon2id passwords, optional TOTP 2FA, server-side sessions with `__Host-` cookies (Secure, HttpOnly, SameSite=Strict), CSRF tokens + Fetch-Metadata checks, exponential login throttling (a browser that has logged in before is counted separately, so strangers cannot lock out a user), audit log, password re-auth for critical actions; HTTPS (TLS 1.2+, AEAD suites), HSTS, strict CSP without inline scripts.
- **Least privilege:** the app runs as UID 10001 without capabilities; a tiny root helper accepts only validated NFS mount requests (`nosuid,nodev,noexec,hard` enforced); read-only root filesystem.
- **Supply chain:** few dependencies, digest-pinned base images, govulncheck, golangci-lint with gosec and Trivy in CI, cosign-signed multi-arch images with SBOM and build-provenance attestation.

Details: [SECURITY.md](SECURITY.md). Please report vulnerabilities privately via
[GitHub Security Advisories](https://github.com/Horizon-Labs-hlabs/blobfish/security/advisories/new).

## Compatibility

- **Object storage:** AWS S3 and S3-compatible services such as Hetzner Object Storage, Ceph RGW, Garage, SeaweedFS, Wasabi or MinIO-compatible servers. CI runs against SeaweedFS; *path-style* addressing and a *compatibility mode* (Content-MD5 instead of SHA-256 checksum headers) can be enabled per connection.
- **Repository storage:** NFSv4.0/4.1/4.2 (mounted by blobfish itself) or any local directory / Docker volume — e.g. an NFS or SMB share already mounted on the host.
- **Hosts:** Linux on amd64 or arm64 with Docker; notes for NAS and Proxmox LXC setups are in the [deployment guide](docs/deployment.md).

## How does it compare?

| | S3 versioning / replication | `rclone sync` | restic / kopia CLI | **blobfish** |
|---|---|---|---|---|
| Copy outside the storage account | replication only | ✅ | ✅ | ✅ |
| Point-in-time snapshots & retention | versioning | ❌ | ✅ | ✅ GFS |
| Deduplication + compression | ❌ | ❌ | ✅ | ✅ |
| Reads S3 *as the source* directly | – | ✅ | via mounts/scripts | ✅ incremental by ETag |
| Folder-level restore into another bucket | manual | manual | manual | ✅ web UI, dry run, verification |
| Web UI, schedules, alerting | console | ❌ | ❌ / KopiaUI for local files | ✅ |

blobfish does not try to replace these tools — it builds on kopia and focuses on one job:
**S3 → independent, encrypted backup → painless restore.**

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `BLOBFISH_KEY_MODE` | `file` | `file` (key volume / Docker secret) or `passphrase` |
| `BLOBFISH_KEY_FILE` | `/keys/master.key` | path of the master key (falls back to `/run/secrets/blobfish_master_key`) |
| `BLOBFISH_LISTEN` | `:8443` | listen address |
| `BLOBFISH_TLS_CERT` / `_KEY` | – | own certificate (otherwise self-signed) |
| `BLOBFISH_TLS_SANS` | – | extra names/IPs for the self-signed certificate |
| `BLOBFISH_TLS_DISABLE` + `BLOBFISH_BEHIND_PROXY` | `false` | only behind a TLS-terminating reverse proxy |
| `BLOBFISH_PROTECT_DAYS` | `14` | snapshots younger than N days are never deleted (host-side setting only) |
| `BLOBFISH_PUBLIC_URL` | – | base URL for links in notifications |
| `BLOBFISH_LOCAL_REPO_ROOT` | `/repos` | allowed location for local repositories |
| `BLOBFISH_MAX_CONCURRENT_RUNS` | `2` | parallel runs |
| `BLOBFISH_CACHE_MB` | `2048` | kopia cache per repository |
| `BLOBFISH_SESSION_IDLE` / `_MAX` | `30m` / `12h` | session timeouts |
| `TZ` | UTC | time zone for schedules |

**NFS prerequisites:** an NFSv4.x export writable for UID/GID 10001 (e.g.
`rw,all_squash,anonuid=10001,anongid=10001`). The container needs `cap_add: SYS_ADMIN` and, on
AppArmor hosts, `apparmor:unconfined` — see [`deploy/docker-compose.yml`](deploy/docker-compose.yml).

**Emergency login:** `docker exec -it blobfish blobfish reset-password admin` (disables TOTP and ends all sessions).

## Documentation

| Document | Content |
|---|---|
| [docs/deployment.md](docs/deployment.md) | prerequisites, NFS export, least-privilege S3 policies, installation, TLS / reverse proxy, hardening |
| [docs/operations.md](docs/operations.md) | schedules, space reclamation, alerting, updates, monitoring, troubleshooting, migration |
| [docs/disaster-recovery.md](docs/disaster-recovery.md) | recovery after losing the container, `/data` or the master key; restore without blobfish |
| [SECURITY.md](SECURITY.md) | security policy, threat model, cryptography, dependencies |
| [CHANGELOG.md](CHANGELOG.md) | release history |

The detailed guides are currently written in German.

## FAQ

<details>
<summary><b>Can I restore without blobfish?</b></summary>

Yes. The repository is a standard kopia repository. With the password from the recovery kit you can
connect the plain `kopia` CLI and restore; every folder contains a `.blobfish-meta` file with the
original S3 keys and metadata. See [docs/disaster-recovery.md](docs/disaster-recovery.md).
</details>

<details>
<summary><b>Does blobfish modify or delete anything in my source buckets?</b></summary>

No. Backups only list and read, so read-only credentials are enough (and recommended). Restores write
only to buckets you explicitly enabled as restore targets, and by default never overwrite.
</details>

<details>
<summary><b>How much storage do I need?</b></summary>

Roughly the size of your data after deduplication and compression, plus the changes kept during the
retention period. The dashboard shows used space and the savings factor per repository.
Already-compressed formats (images, videos, archives) do not shrink further.
</details>

<details>
<summary><b>Can I store the backups in S3 instead of NFS?</b></summary>

Not yet. Repositories live on NFSv4 or a local directory, which keeps the backups independent of the
object storage they protect.
</details>

<details>
<summary><b>Does it work with MinIO, Ceph, Hetzner, Wasabi …?</b></summary>

blobfish only uses the standard S3 API (ListObjectsV2, GetObject, PutObject, multipart upload).
Enable *path-style* for endpoints without virtual-host buckets and the *compatibility mode* if a
provider rejects SHA-256 checksum headers.
</details>

<details>
<summary><b>What happens if a backup runs while objects change?</b></summary>

S3 has no point-in-time listing, so a snapshot reflects the objects as they were read during the run;
the listing time is recorded with the snapshot. Objects that change mid-read are detected
(`If-Match`) and reported instead of being stored half-written.
</details>

## Development & contributing

Only Docker is needed — Go runs in a container:

```bash
make test          # vet + unit tests (incl. fuzz seeds)
make integration   # S3 integration tests against SeaweedFS (normal + compatibility mode)
make gui           # builds the image and runs the full web-UI journey incl. NFS
make dr            # disaster-recovery test from the repository alone
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the project layout and pull-request guidelines, and
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).

### Releases

Pushing a SemVer tag (`git tag -a v0.2.0 -m "blobfish v0.2.0" && git push origin v0.2.0`) runs the
full CI, builds `linux/amd64` + `linux/arm64`, scans with Trivy, publishes
`ghcr.io/horizon-labs-hlabs/blobfish` (`X.Y.Z`, `X.Y`, `latest`), signs it with cosign, attaches
build provenance and creates the GitHub release with a pinned `docker-compose.yml`, deploy bundle,
SBOM and `SHA256SUMS`. Before 1.0, minor versions may contain breaking changes (listed in the
[changelog](CHANGELOG.md)).

## License

blobfish is open source under the [Apache License 2.0](LICENSE). Third-party components are listed in [NOTICE](NOTICE).

---

<p align="center">
  Made by <a href="https://hlabs.biz"><b>Horizon Labs</b></a> ·
  <a href="https://hlabs.biz/blobfish.html">blobfish website</a> ·
  <a href="https://hlabs.biz/blobfish.html#kontakt">Contact</a>
</p>
