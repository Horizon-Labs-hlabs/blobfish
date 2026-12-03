# Contributing to blobfish

Thanks for your interest in improving blobfish! Bug reports, ideas and pull requests are welcome.

## Ground rules

- **Data safety first.** blobfish protects other people's data. Changes to backup, restore,
  retention or crypto code need tests that prove the data comes back byte for byte.
- **No secrets** in issues, logs, screenshots or test fixtures.
- **Security issues** are reported privately, see [SECURITY.md](SECURITY.md).
- Be kind – see the [Code of Conduct](CODE_OF_CONDUCT.md).

## Development setup

You only need Docker – Go runs in a container:

```bash
git clone https://github.com/Horizon-Labs-hlabs/blobfish.git && cd blobfish
make test          # go vet + unit tests (incl. fuzz seeds)
make integration   # S3 integration tests against SeaweedFS (normal + compatibility mode)
make gui           # builds the image and drives the full web UI journey incl. NFS
make dr            # disaster-recovery test (run after `make gui`)
make vuln          # govulncheck
```

`scripts/go.sh` runs any Go command in the official `golang` image, e.g. `scripts/go.sh build ./...`.

## Project layout

| Path | Content |
|---|---|
| `cmd/blobfish` | entrypoint: supervisor, web app, mount helper, CLI (`key`, `reset-password`, …) |
| `internal/engine` | backup, restore, browse, verification, retention, shrink guard |
| `internal/s3fs` | S3 bucket as kopia file tree (name encoding, metadata sidecar) |
| `internal/repo` | wrapper around the kopia library |
| `internal/web`, `web/` | web UI (Go templates, own CSS/JS, strict CSP) |
| `internal/app` | job runner, scheduler, health checks, notifications |
| `test/e2e` | integration, GUI and disaster-recovery tests |

## Pull requests

1. Open an issue first for larger changes so we can agree on the approach.
2. Keep PRs focused; add tests and update docs and `CHANGELOG.md`.
3. CI must be green (unit, integration, GUI, disaster recovery, govulncheck, Trivy).
4. By submitting a PR you agree that your contribution is licensed under the
   [Apache License 2.0](LICENSE).

## Releases

Maintainers release by pushing a SemVer tag (`git tag -a v0.2.0 -m … && git push origin v0.2.0`);
the release workflow builds, scans, signs and publishes everything. See the README.
