# Native SSH migration

Windows x64 Release, baseline `acf4f3d`. Lizard 1.26.2 counts non-comment source
lines (NLOC) and sums cyclomatic complexity (CCN) across functions.

| Scope | libssh NLOC | wolfSSH NLOC | libssh CCN | wolfSSH CCN |
| --- | ---: | ---: | ---: | ---: |
| Enabled dependency C sources | 56,683 | 40,602 | 15,517 | 12,352 |
| Project integration files | 3,783 | 3,804 | 1,261 | 1,284 |

These historical measurements cover enabled dependency C sources after preprocessing
and complete project integration files before preprocessing. The comparison targets
were retired after the migration.

The Go launcher resolves trusted keys and unlocks private identities. The workers
check the negotiated fingerprint before authentication and keep it pinned through
reconnects. Each rejected identity needs a new wolfSSH session before exec. Only
the native mount, export and tunnel transports changed. The Go SSH client is unchanged.
