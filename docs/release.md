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

The `plan9` branch has an independent prerelease channel. Tag a tested commit as
`oX.Y.Z` and push that tag. Its [publish workflow](../.github/workflows/publish-plan9.yml)
verifies passing Tests on `plan9`, then publishes `o`-prefixed archives. The first
channel release is `o0.13.9`. Windows packages include the signed WinDivert
runtime and its upstream license and README.

Installers announce the release files before downloading and show progress in
an interactive terminal. When a first connection needs another platform's
archive, the client reports its download before verifying the checksum and
transferring the executable to the remote host.

The remote service sends its protocol identifier, full release version, and hostname
before the client sends a command. The client checks the protocol and release before
starting work. Successful shell and file setup replies reuse that version check, and
the shell client uses the hostname from the greeting.

## Updating an installation

Both installers pass the destination as `install --apply :PATH`. When pinning an older
release with a different command syntax, use the install script from its tag.

Updates verify the release checksum and executable version before replacement. Installation
reviews only the local account daemon and its tasks. Before uploading a missing remote release,
the client checks its older deployments on that SSH account. If an older release still has
tasks, the upload stops and shows the reset command. Otherwise, the older releases clear their
own state and the client removes their executables before uploading the new release.

Stopping all tasks shows the task list and requires confirmation. Reset shows the host and
release versions and requires confirmation even for an empty task list. `ssho kill HOST --all --reset` reviews all releases deployed by this
client on that SSH account. It uses each release's own server to review and stop its tasks and
clear its state, then removes its executable over SFTP. A release that fails review or shutdown
is left installed and reported.
