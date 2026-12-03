# Release

1. Push to `main` and wait for [Tests](../.github/workflows/tests.yml) to pass on the exact
   commit. [CI](../.github/workflows/ci.yml) builds Linux and Windows amd64 and macOS arm64 archives.
2. At the intended commit, run `git tag vX.Y.Z` and
   `git push origin vX.Y.Z`. [Publish](../.github/workflows/publish.yml)
   builds all three archives and publishes them with their `SHA256SUMS`,
   using the pushed tag as the binary version. It generates the GitHub release notes.
3. Verify the published commit/tag, all three archives and their checksums. Retain
   published tags and assets unchanged. A client can need either archive from
   its exact release to deploy to a new host.

Run `go run ./scripts` to build development packages using the nearest
full release tag for managed connections. The [single-binary build](build.md)
reports `dev`.

Installers announce the release files before downloading and show progress in
an interactive terminal. When a first connection needs another platform's
archive, the client reports its download before verifying the checksum and
transferring the executable to the remote host.

The remote service sends its protocol identifier, full release version, and hostname
before the client sends a command. The client checks the protocol and release before
starting work. Successful shell and file setup replies reuse that version check, and
the shell client uses the hostname from the greeting. An older deployment can remain active
while the client deploys its own
release to a separate version directory.

## Updating an installation

Both installers pass the destination as `install --apply :PATH`. When pinning an older
release with a different command syntax, use the install script from its tag.

Updates verify the release checksum and executable version before replacement. Active tasks
require confirmation of the reviewed snapshot. Reset requires confirmation even for an empty
task list. Failed shutdown leaves state in place. Remote reset removes the selected deployment
over the authenticated SFTP connection after the server clears its state.
