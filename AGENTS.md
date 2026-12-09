# Contributor constraints

- Keep implementations and workflows simple. Avoid speculative fallbacks and redundant checks.
  The publisher handles release failures.
- Support amd64 Linux and Windows 11 / Server 2025 or newer as core clients and hosts.
- Manage only the authenticated account's daemon and registered tasks. Verify process identity
  before signaling. Never kill by name or adopt unregistered processes. Normal connections
  require an exact full release match. Follow the [release](docs/release.md) and
  [approval](docs/approval.md) safeguards.
- Keep published tags immutable and verify published assets before pruning old releases.
- Edit and commit locally. Use Git and the configured remote to fetch, sync, and push those
  commits. Never use a connector or API to edit tracked files, create commits, or advance branches.
  For other GitHub operations, try the connector first, then Git over SSH where applicable,
  and report remaining blockers.
- Use the shared PATH toolchain and verify required versions. Get approval before substituting
  private runtimes, lowering requirements, or installing tools.
- Define CLI grammar once. Keep parsing and help free of side effects. Make destructive
  consequences and confirmations explicit.

## Tests and builds

- Rely primarily on `tests/integration`. Name scenarios for observable behavior and show setup,
  action, and outcome. Cover workflows and key boundaries such as ownership, consent, failure,
  and cleanup. Explain non-obvious invariants where exercised.
- Limit package tests to unit tests of pure, side-effect-free functions in core modules.
- After code changes, review and update affected integration scenarios, fixtures, protocol
  definitions, and assertions. Add examples for new lasting contracts. Use disposable checks
  for ordinary changes. Avoid duplicate cases and incidental wording assertions.
- Run Go build, test, and vet through `go run ./scripts go ...` for the pinned SSH and WinFsp
  patches. Run unit tests with `go run ./scripts go test ./...`. See [build and validation](docs/build.md)
  and [CI workflows](.github/workflows/).

## Documentation

- Keep only `README.md` and `AGENTS.md` at the root, with the license at `LICENSE.txt`.
  Put other docs in `docs/`. Limit each to 200 lines except `glossary.md`, aim for 100 columns,
  and preserve third-party license notices verbatim.
- Link to code and tests for implementation details. Use CLI help for syntax and defaults.
  Update relevant docs and diagrams when behavior changes.
