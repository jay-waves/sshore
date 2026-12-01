#!/bin/sh
# Linux amd64 and Apple Silicon release installer.
# Downloads HTTPS assets, verifies SHA256SUMS and version, then atomically installs.
# Requires curl, tar and sha256sum/shasum. Default: ~/.local/bin; --bin-dir overrides.
# No sudo. Upgrades stop the account daemon after any task confirmation.
# Usage: curl -fsSL https://raw.githubusercontent.com/jay-waves/sshore/main/install.sh | sh -s -- [--version 0.3.2] [--bin-dir DIR]
set -eu

fail() { printf 'sshore install: %s\n' "$*" >&2; exit 1; }
usage() {
    cat <<'HELP'
Usage: sh install.sh [--version X.Y.Z] [--path PATH | --bin-dir DIRECTORY]

Install a published Linux amd64 or macOS arm64 release and add its directory to user PATH.
Default: latest release into $HOME/.local/bin. Explicit --version is recommended
when matching a local client. Requires curl, tar and sha256sum (or shasum).
The installer reviews running tasks before replacement.
Windows clients: use install.ps1 or the matching release ZIP.
HELP
}

add_to_path() {
    quoted_dir=$(printf '%s' "$install_bin_dir" | sed "s/'/'\\\\''/g")
    assignment="sshore_install_dir='$quoted_dir'"
    for profile in "$HOME/.profile" "$HOME/.bashrc" "$HOME/.zshenv"; do
        if [ ! -f "$profile" ] || ! grep -Fqx -- "$assignment" "$profile"; then
            {
                printf '\n%s\n' '# sshore executable directory' "$assignment"
                printf '%s\n' 'case ":$PATH:" in *":$sshore_install_dir:"*) ;; *) export PATH="$sshore_install_dir:$PATH" ;; esac'
                printf '%s\n' 'unset sshore_install_dir'
            } >> "$profile"
        fi
    done
}

main() {
    install_version=
    install_bin_dir=
    install_path=
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --version|--bin-dir|--path)
                [ "$#" -ge 2 ] && [ -n "$2" ] || fail "missing value for $1"
                case "$1" in
                    --version) install_version=$2 ;;
                    --bin-dir) install_bin_dir=$2 ;;
                    --path) install_path=$2 ;;
                esac
                shift 2 ;;
            -h|--help) usage; return ;;
            *) fail "unknown option: $1" ;;
        esac
    done
    if [ -n "$install_path" ]; then
        [ -z "$install_bin_dir" ] || fail '--path and --bin-dir cannot be combined'
        case "$install_path" in /*) ;; *) fail '--path must be absolute' ;; esac
        install_bin_dir=$(dirname -- "$install_path")
        install_name=$(basename -- "$install_path")
    else
        install_bin_dir=${install_bin_dir:-${HOME:?HOME must be set}/.local/bin}
        install_name=sshore
    fi
    if [ -n "$install_version" ]; then
        valid_version "$install_version" || fail 'version must be X.Y.Z (without v)'
    fi
    case "$(uname -s)/$(uname -m)" in
        Linux/x86_64|Linux/amd64) install_platform=linux_amd64 ;;
        Darwin/arm64) install_platform=darwin_arm64 ;;
        *) fail 'unsupported CPU architecture or platform (requires Linux amd64 or macOS arm64)' ;;
    esac
    for dependency in curl tar awk mktemp; do
        command -v "$dependency" >/dev/null 2>&1 || fail "required command missing: $dependency"
    done
    if command -v sha256sum >/dev/null 2>&1; then
        install_hasher=sha256sum
    elif command -v shasum >/dev/null 2>&1; then
        install_hasher=shasum
    else
        fail 'required command missing: sha256sum or shasum'
    fi

    # Downloads and checksum verification precede changes to the installation.
    umask 077
    install_tmp=$(mktemp -d "${TMPDIR:-/tmp}/sshore-install.XXXXXXXX")
    trap 'rm -rf "$install_tmp"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM HUP
    install_releases=https://github.com/jay-waves/sshore/releases
    if [ -n "$install_version" ]; then
        install_checks_url=$install_releases/download/v$install_version/SHA256SUMS
    else
        install_checks_url=$install_releases/latest/download/SHA256SUMS
    fi
    if [ -z "$install_version" ]; then
        download "$install_checks_url" "$install_tmp/SHA256SUMS" 262144
        # Infer the version from a single matching asset, without jq or API quota.
        install_version=$(awk -v platform="$install_platform" '
            $2 ~ ("^sshore_[0-9]+\\.[0-9]+\\.[0-9]+_" platform "\\.tar\\.gz$") {
                split($2, parts, "_"); version=parts[2]; n++
            }
            END { if (n==1) print version; else exit 1 }
        ' "$install_tmp/SHA256SUMS") || fail 'release manifest does not identify one matching platform asset'
        valid_version "$install_version" || fail 'invalid version in release manifest'
    fi
    install_asset=sshore_${install_version}_${install_platform}.tar.gz
    [ -f "$install_tmp/SHA256SUMS" ] || download "$install_checks_url" "$install_tmp/SHA256SUMS" 262144
    install_archive=$install_tmp/$install_asset
    download "$install_releases/download/v$install_version/$install_asset" "$install_archive" 67108864
    verify_archive "$install_tmp/SHA256SUMS" "$install_archive" || fail 'SHA256 mismatch or invalid checksum entry'
    entry=$(LC_ALL=C tar -tvzf "$install_archive" -- sshore) || fail 'cannot inspect release archive'
    case "$entry" in -* ) ;; *) fail 'release executable must be a regular file' ;; esac
    [ "$(printf '%s\n' "$entry" | wc -l)" -eq 1 ] || fail 'duplicate release executable'
    (ulimit -f 65536; tar -xzOf "$install_archive" -- sshore > "$install_tmp/sshore") || fail 'cannot extract sshore'
    [ -s "$install_tmp/sshore" ] && [ "$(wc -c < "$install_tmp/sshore")" -le 67108864 ] || fail 'invalid release executable size'

    # Use an absolute directory so options/relative paths cannot confuse tools.
    mkdir -p -- "$install_bin_dir"
    install_bin_dir=$(cd -- "$install_bin_dir" && pwd -P)
    install_target=$install_bin_dir/$install_name
    [ ! -d "$install_target" ] || fail 'installation target is a directory'
    chmod 755 "$install_tmp/sshore"
    [ "$("$install_tmp/sshore" --version)" = "sshore $install_version" ] || fail 'binary version does not match release'
    # Select the staged binary's CLI, including for pinned older releases.
    install_help=$("$install_tmp/sshore" --help) || fail 'cannot read staged client help'
    install_action=bootstrap
    if printf '%s\n' "$install_help" | grep -Eq '^[[:space:]]+install[[:space:]]'; then
        install_action=install
    fi
    install_endpoint=here:
    if printf '%s\n' "$install_help" | grep -q '^Endpoints: : '; then
        install_endpoint=:
    fi

    # Keep the script's stdin on the pipe. Only the apply step reads from the
    # terminal when available; otherwise it inherits stdin (e.g. SSH exec).
    if ( : 2>/dev/null </dev/tty ); then
        "$install_tmp/sshore" "$install_action" --apply "$install_endpoint$install_target" </dev/tty
    else
        "$install_tmp/sshore" "$install_action" --apply "$install_endpoint$install_target"
    fi
    add_to_path
    if [ "$install_platform" = darwin_arm64 ] && [ ! -d /Library/Filesystems/macfuse.fs ]; then
        printf '%s\n' 'Optional for mount: download macFUSE from https://macfuse.github.io/' >&2
    fi
    printf 'Installed sshore %s: %s\n' "$install_version" "$install_target"
    printf '%s\n' 'SHA256 verified. No sudo required.'
    printf '%s\n' 'Managed SSH connections deploy the matching server automatically.'
    printf 'Added %s to user PATH; start a new shell to apply it.\n' "$install_bin_dir"
}

valid_version() {
    # No shell expressions, URL path components, prereleases or ambiguous names.
    printf '%s\n' "$1" | awk '/^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/ {ok=1} END {exit !(ok && NR==1)}'
}
verify_archive() {
    [ -f "$1" ] && [ -f "$2" ] &&
        [ "$(wc -c < "$1")" -le 262144 ] &&
        [ "$(wc -c < "$2")" -le 67108864 ] || return 1
    expected=$(awk -v name="$install_asset" '$2==name || $2=="*" name { hash=$1; n++ } END { if (n==1) print tolower(hash); else exit 1 }' "$1") || return 1
    if [ "$install_hasher" = sha256sum ]; then
        actual=$(sha256sum "$2") || return 1
    else
        actual=$(shasum -a 256 "$2") || return 1
    fi
    [ "${actual%% *}" = "$expected" ]
}
download() {
    printf 'Downloading %s\n' "${1##*/}" >&2
    install_progress=--silent
    if [ -t 2 ]; then install_progress=--progress-bar; fi
    curl --disable "$install_progress" --max-filesize "$3" --fail --show-error --location --proto '=https' --proto-redir '=https' \
        --tlsv1.2 --connect-timeout 15 --max-time 180 --retry 2 "$1" -o "$2" || fail "download failed: $1"
}

# Wrapping execution in a function prevents a partial download from running an
# incomplete installer body. Update approval uses the controlling terminal.
main "$@"
