# `oc-ols` CLI — distribution (how)

How the CLI binary is built, versioned, and published for end-user download.

**Ticket:** [OLS-1062](https://redhat.atlassian.net/browse/OLS-1062)

---

## Overview

GoReleaser builds `oc-ols` binaries. GitHub Actions publishes them through GitHub Releases. The binary is an `oc` CLI plugin: the `oc-` name prefix lets `oc` auto-discover it as `oc ols <subcommand>` when placed in `$PATH`. It also works standalone (`./oc-ols ask "question"`) without `oc` installed.

---

## Build targets

| OS | Architecture |
|---|---|
| linux | amd64 |
| linux | arm64 |
| darwin | amd64 |
| darwin | arm64 |

---

## Release model

- **Trigger:** push to `main`, path-filtered (see below).
- **Versioning:** No semver tags. GoReleaser injects its Git summary (`{{ .Summary }}`) into `cli.Version` at build time.
- **Build step:** GoReleaser cross-compiles binaries with cgo disabled and creates archives in `--snapshot` mode. This step does not publish a release.
- **Publish step:** GitHub Actions uploads all assets to a draft release with a unique tag that points to the built commit. The workflow checks the asset names and SHA-256 digests before publishing the draft as latest. Failed uploads leave the previous public release intact.
- **Download URLs:** `/releases/latest/download/` points to the current release. When downloading both an archive and its checksum, use the same release tag for both downloads. The workflow does not delete previous releases.
- **Artifacts:** Four tarballs (`oc-ols_{os}_{arch}.tar.gz`) and `checksums.txt` (SHA-256).

---

## Path filter

The workflow triggers only when changes touch CLI-relevant paths:

```text
cmd/oc-ols/**
cli/**
go.mod
go.sum
.goreleaser.yaml
.github/workflows/release-cli.yml
```

---

## Key files

| File | Role |
|---|---|
| `.goreleaser.yaml` | Build config: targets `cmd/oc-ols`, cross-compiles 4 platforms, ldflags version injection, tarball archives, SHA256 checksums |
| `.github/workflows/release-cli.yml` | GitHub Actions workflow: path-filtered push to main, runs a GoReleaser snapshot build, verifies draft assets, and publishes the release |

---

## Version injection

`cli/version.go` declares `var Version = "dev"`. GoReleaser overrides at build time:

```yaml
builds:
  - main: ./cmd/oc-ols
    ldflags:
      - -X github.com/openshift/lightspeed-operator/cli.Version={{ .Summary }}
```

---

## Installation

```bash
# Linux amd64
curl -L https://github.com/openshift/lightspeed-operator/releases/latest/download/oc-ols_linux_amd64.tar.gz | tar xz
sudo mv oc-ols /usr/local/bin/

# macOS Apple Silicon
curl -L https://github.com/openshift/lightspeed-operator/releases/latest/download/oc-ols_darwin_arm64.tar.gz | tar xz
sudo mv oc-ols /usr/local/bin/
```

---

## Not covered

- Homebrew tap or formula
- RPM/DEB packaging
- `oc` plugin discovery integration
- Semver release tagging
- Windows binaries

---

## Cross-references

- CLI architecture and command tree: **how/cli.md**
- Version variable location: `cli/version.go`
