# Native SSH migration

Windows x64 Release, baseline `acf4f3d`. Lizard 1.26.2 counts non-comment source
lines (NLOC) and sums cyclomatic complexity (CCN) across functions.

| Scope | libssh NLOC | wolfSSH NLOC | libssh CCN | wolfSSH CCN |
| --- | ---: | ---: | ---: | ---: |
| Enabled dependency C sources | 56,683 | 40,602 | 15,517 | 12,352 |
| Project integration files | 3,783 | 3,804 | 1,261 | 1,284 |

For dependencies, configure the Windows preset with `SSHO_SSH_SIZE_PROBES=ON`
and `CMAKE_EXPORT_COMPILE_COMMANDS=ON`. Compare the `ssh` and `mbedcrypto` targets
against `wolf-client`. Use each compilation database entry's definitions and
include paths with MSVC `/E`. Keep only lines attributed by line markers to the
input C file. Exclude headers, project glue and inactive conditional code. This
measures enabled source, before linker elimination. Counting entire upstream files
would also count algorithms excluded by the [configuration](../common/wolf/user_settings.h).

For project code, compare the complete production C++, C and Go files touched by
the migration, including the launcher's trust and identity handling. Include
`common/mbedtls` on the old side and the new settings and shared export digest
header on the new side. Exclude tests, CMake, documentation and optional probes.
These are raw sources, so the two rows have different scopes and should stay separate.

The Go launcher resolves trusted keys and unlocks private identities. The workers
check the negotiated fingerprint before authentication and keep it pinned through
reconnects. Each rejected identity needs a new wolfSSH session before exec. Only
the native mount, export and tunnel transports changed. The Go SSH client is unchanged.
