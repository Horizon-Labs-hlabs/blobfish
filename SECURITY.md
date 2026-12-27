# Security Policy

## Reporting a vulnerability

Please **do not open public issues** for security problems. Report them privately via
[GitHub → Security → Report a vulnerability](https://github.com/Horizon-Labs-hlabs/blobfish/security/advisories/new)
or by e-mail to [hello@hlabs.biz](mailto:hello@hlabs.biz) (subject: "blobfish security").
We acknowledge reports within 3 working days and coordinate a fix and disclosure with you.

## Supported versions

| Version | Supported |
|---|---|
| latest 0.x release | ✅ security fixes |
| older 0.x releases | ❌ please update |

The security model below is also available [in German](docs/security.de.md).

---

# Security model of blobfish

## Goals

1. **Confidentiality of the backup data**, also towards whoever runs the NFS storage.
2. **Integrity and recoverability**: tampering, bit rot and incomplete backups are detected.
3. **Protection of credentials** (S3 keys, repository passwords) in the configuration database.
4. **Access control of the web UI**.

## Cryptography

| Purpose | Method |
|---|---|
| Backup contents | AES-256-GCM, one key per content derived with HMAC-SHA256 (kopia `AES256-GCM-HMAC-SHA256`) |
| Content IDs / deduplication | BLAKE3-256, keyed with a repository secret (prevents conclusions about known files) |
| Error correction | Reed-Solomon with CRC32, 2 % overhead |
| Repository password | 256 random bits, kopia KDF scrypt (65536, 8, 1) |
| Secrets in SQLite | XChaCha20-Poly1305, 192-bit random nonce, AAD = `table\|column\|row id` |
| Master key (passphrase mode) | Argon2id (64 MiB, t=3, p=4), a key check value detects wrong passphrases |
| Login passwords | Argon2id (64 MiB, t=3, p=4), PHC format, constant time also for unknown users |
| Session token | 256 random bits; stored in the database only as SHA-256 |
| TLS | TLS 1.2+ (ECDHE + AEAD only), TLS 1.3 preferred; self-signed ECDSA P-256 or your own certificate |

## Master key

- **Key file mode** (default): the key lives in the volume `blobfish-key` (`/keys`, directory 0700, file 0400, root), created with `blobfish key init` or taken over with `key import`. A Docker secret is possible as an alternative. The root supervisor reads the key and hands it to the unprivileged app process through a pipe. The app (UID 10001) cannot even open `/keys`. An existing key is never overwritten.
- **Passphrase mode**: the key exists only in RAM. After every restart blobfish is locked until a signed-in user enters the passphrase; scheduled runs pause until then.
- Back up the master key or passphrase separately. If it is lost, only the *stored credentials* become unusable. The backups themselves stay recoverable with the **recovery kit**.

## Web UI

- First-time setup only with the setup token from the container log, so nobody else can take over the instance.
- Cookies: `__Host-` prefix, `Secure`, `HttpOnly`, `SameSite=Strict`. A new session ID is issued after login and after 2FA; sessions end after inactivity or a maximum lifetime.
- CSRF token for every state-changing request, plus checks of `Sec-Fetch-Site` and `Origin`.
- Throttling with exponential backoff (up to 15 minutes) for login, TOTP, unlocking and password re-entry. Logins are limited per client address and per username.
- A browser that has logged in before is throttled separately (signed cookie, valid for 180 days, invalidated by a password change), so strangers cannot lock out the real user with failed logins. The cookie does not replace password or TOTP.
- The password must be entered again to: download the recovery kit, remove a repository, disable TOTP.
- CSP `default-src 'none'; script-src 'self'; style-src 'self'`, no inline scripts and no third-party scripts. All output is escaped for its context (`html/template`). S3 keys are treated as hostile input.
- Backed-up files are only served as `application/octet-stream` downloads and never rendered in the app's origin.
- The audit log records every security-relevant action. Secrets never end up in logs or HTML.

## Process and container hardening

- The app runs as UID 10001 without capabilities. Root only runs the mount helper, which knows exactly three operations over a Unix socket (0600, peer UID check): mount, unmount, status.
- Mounts are limited by an allow list for server, export, version and options. `nosuid,nodev,noexec,hard` are enforced, the target is always `/mnt/blobfish/<id>`. No shell is involved.
- `mount.nfs` is in the image without the setuid bit. Python, rpcbind and NFS server daemons are not included.
- Compose defaults: `read_only`, `cap_drop: ALL` plus minimal capabilities, `no-new-privileges`.
- Local repositories are restricted to `BLOBFISH_LOCAL_REPO_ROOT`.

## Integrity of the backups

- Every content that is read is decrypted with authentication (GCM tag + hash).
- S3 source: GET with `If-Match` (ETag); for simple ETags the MD5 is checked as well, and the length.
- S3 target: SHA-256 checksum per request/part (checked by the server) or Content-MD5 in compatibility mode, optionally reading back and comparing.
- Verification jobs check all snapshots and read an adjustable share completely. Tampered pack files are detected (see the integration test).
- Objects whose names kopia would otherwise interpret as control files (`.kopiaignore`, `CACHEDIR.TAG`) are treated as normal data.
- **Completeness:** after every backup blobfish compares the number of listed objects with the number of stored ones. Differences turn the run into "with warnings", are listed in the log and reported.
- **Faulty sources:** blobfish never writes to source buckets. If an object changes during the download, it is rejected (412/length check) and counted as missing, never backed up by half. An empty or strongly shrunken source (wrong prefix, revoked permissions) triggers the **shrink protection**: the snapshot is stored, but retention is suspended until a user confirms the new size with their password. Empty snapshots therefore never push out good ones.

## Threat model: deletion of production data *and* backups

| The attacker has … | What blobfish prevents | What you need in addition |
|---|---|---|
| the S3 credentials of the **source** (e.g. read out of blobfish) | blobfish only needs read permission (see [docs/deployment.md](docs/deployment.md)); nothing can be deleted with these credentials | actually use the read-only policy; versioning/Object Lock in the production bucket |
| production credentials and deletes all objects | The backups stay untouched. The shrink protection keeps empty snapshots from pushing out the good ones and reports the incident | – |
| a **UI session** of blobfish | There is no function to delete snapshots or repository data. Applying retention now, overwriting restores, confirming a shrunken source and changing notifications require the password (with TOTP enabled, a stolen session alone is not enough). Retention never removes snapshots younger than `BLOBFISH_PROTECT_DAYS` (default 14); this period can only be changed on the host | enable TOTP; set up notifications (every change is in the audit log) |
| **root on the blobfish host** | nothing: the NFS repository is mounted writable | **Immutable snapshots on the storage** (ZFS/TrueNAS snapshots, Synology "Immutable Snapshots", NetApp SnapLock …) whose deletion the blobfish host cannot control; ideally also an offline or second copy |

In short: blobfish protects against operating errors, compromised S3 credentials and hijacked UI sessions. Against a compromised backup host only protection **in the storage system itself** helps. It belongs to every production deployment.

## Keys you must not lose

| What | Where it is backed up | Recovery |
|---|---|---|
| Repository password | recovery kit (mandatory on creation, warning until confirmed) | connect the repository, kopia CLI |
| Master key / passphrase | by the operator (warning on the dashboard until confirmed) | decrypts the credentials in the database and in configuration backups |
| Configuration including sealed S3 credentials | automatically after every backup in every repository (source `blobfish-config`) | [docs/disaster-recovery.md](docs/disaster-recovery.md), tested in CI (`test/e2e/dr.sh`) |

## Dependencies and updates

- Go 1.27, kopia v0.23.1 (library, wrapped behind `internal/repo`), aws-sdk-go-v2, modernc.org/sqlite (pure Go), golang.org/x/crypto. No third-party cron, TOTP or JavaScript framework code.
- Checked as of 2026-12-01: `govulncheck`: no findings; Trivy image scan: 0 vulnerabilities.
- **Known notice:** CVE-2026-124029 (path traversal in kopia's *local* restore, "up to 0.23.1") does not affect blobfish. blobfish does not use this function, writes only to S3 or into a tar stream and validates every entry name. kopia is updated as soon as a fix is available.
- Update process: Dependabot PRs → CI (unit, integration and UI tests, govulncheck, Trivy) → for kopia updates also the restore suite (`test/e2e/run.sh`, `COMPAT=1`) and the kopia CLI fallback test.
