# Installation and releases

## Install the standalone CLI

Harnest releases ship a single pure-Go `harnest` executable containing the
CLI, compiler, loop runtime, Playground, and Go-native Harnest Studio. No
Python runtime bootstrap or `uv` download is required.

```bash
curl -fsSL \
  https://raw.githubusercontent.com/Usefused/harnest/main/install.sh |
  sh
harnest doctor
```

Use `HARNEST_YES=1` for non-interactive CI installs, `HARNEST_VERSION=vX.Y.Z`
to pin a version, and `HARNEST_INSTALL_DIR` to select a destination directory.
On Windows, releases ship an MSI installer and verified ZIP archive.

## Publish a release

Releases use GoReleaser v2 and Release Please (`release-type: go`). Each
platform archive contains the `harnest` executable, `LICENSE`,
`THIRD_PARTY_NOTICES.md`, and `README.md`, with SHA-256 verification in
`checksums.txt`.

Run local validation before cutting a release:

```bash
make quality
make test-contracts
goreleaser check
goreleaser release --snapshot --clean
```
