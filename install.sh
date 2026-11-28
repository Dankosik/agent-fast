#!/usr/bin/env bash
set -euo pipefail

REPO="Dankosik/agent-fast"
BIN_NAME="agent-fast"
API_LATEST_URL="https://api.github.com/repos/${REPO}/releases/latest"

VERSION="${AGENT_FAST_VERSION:-}"
BIN_DIR="${AGENT_FAST_BIN_DIR:-${HOME:+${HOME}/.local/bin}}"
BASE_URL="${AGENT_FAST_BASE_URL:-}"
DRY_RUN=0

TMP_DIR=""
TMP_TARGET=""

cleanup() {
  if [[ -n "${TMP_TARGET}" && -e "${TMP_TARGET}" ]]; then
    rm -f -- "${TMP_TARGET}"
  fi
  if [[ -n "${TMP_DIR}" && -d "${TMP_DIR}" ]]; then
    rm -rf -- "${TMP_DIR}"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

die() {
  printf 'Error: %s\n' "$*" >&2
  exit 1
}

usage_err() {
  printf 'Error: %s\n\n' "$*" >&2
  print_help >&2
  exit 2
}

print_help() {
  cat <<'EOF'
agent-fast installer — downloads, verifies (SHA-256), and installs agent-fast without sudo.

Usage:
  install.sh [options]

Options:
  --version <tag>     Release tag to install (e.g. v0.3.1; env: AGENT_FAST_VERSION).
                      Defaults to the latest GitHub release.
  --bin-dir <dir>     Destination directory (default: $HOME/.local/bin; env: AGENT_FAST_BIN_DIR).
  --base-url <url>    Override base directory URL containing <archive> and SHA256SUMS
                      (env: AGENT_FAST_BASE_URL; supports file:// for offline testing).
  --dry-run           Print resolved platform, URLs, and target path without downloading.
  -h, --help          Show this help message.

Environment:
  AGENT_FAST_VERSION  Same as --version
  AGENT_FAST_BIN_DIR  Same as --bin-dir
  AGENT_FAST_BASE_URL Same as --base-url
  GITHUB_TOKEN        Optional GitHub token sent ONLY to api.github.com when resolving latest release

Examples:
  curl -fsSL https://raw.githubusercontent.com/Dankosik/agent-fast/v0.3.1/install.sh | AGENT_FAST_VERSION=v0.3.1 bash
  ./install.sh --version v0.3.1 --bin-dir "$HOME/.local/bin"
  ./install.sh --version v0.3.1 --dry-run
EOF
}

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    die "Required command not found: $1"
  fi
}

detect_os() {
  local raw
  raw="$(uname -s)"
  case "${raw}" in
    Darwin) printf 'darwin\n' ;;
    Linux)  printf 'linux\n' ;;
    *)      die "Unsupported operating system: ${raw} (supported: darwin, linux)" ;;
  esac
}

detect_arch() {
  local raw
  raw="$(uname -m)"
  case "${raw}" in
    arm64|aarch64) printf 'arm64\n' ;;
    x86_64|amd64)  printf 'amd64\n' ;;
    *)             die "Unsupported architecture: ${raw} (supported: arm64, amd64)" ;;
  esac
}

resolve_latest_version() {
  require_cmd curl
  local api_json=""
  local tag=""

  # Send GITHUB_TOKEN strictly to api.github.com (never to download URLs).
  if [[ -n "${GITHUB_TOKEN:-}" ]]; then
    api_json="$(curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 15 \
      -H "Accept: application/vnd.github+json" \
      -H "X-GitHub-Api-Version: 2022-11-28" \
      -H "Authorization: Bearer ${GITHUB_TOKEN}" \
      "${API_LATEST_URL}")" || die "Failed to query latest release from ${API_LATEST_URL}"
  else
    api_json="$(curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 15 \
      -H "Accept: application/vnd.github+json" \
      -H "X-GitHub-Api-Version: 2022-11-28" \
      "${API_LATEST_URL}")" || die "Failed to query latest release from ${API_LATEST_URL}"
  fi

  if command -v jq >/dev/null 2>&1; then
    tag="$(printf '%s\n' "${api_json}" | jq -r '.tag_name // empty' 2>/dev/null || true)"
  else
    tag="$( (printf '%s\n' "${api_json}" \
      | grep -Eo '"tag_name"[[:space:]]*:[[:space:]]*"[^"]+"' \
      | head -n 1 \
      | sed -E 's/.*"([^"]+)"$/\1/') || true )"
  fi

  if [[ -z "${tag}" ]]; then
    die "Could not resolve latest release tag from ${API_LATEST_URL} (set AGENT_FAST_VERSION or GITHUB_TOKEN)"
  fi
  printf '%s\n' "${tag}"
}

download_file() {
  local url="$1"
  local dest="$2"
  local strict_https="$3"

  if [[ "${strict_https}" == "1" ]]; then
    curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 15 -o "${dest}" "${url}" \
      || die "Failed to download ${url}"
  else
    curl -fsSL --connect-timeout 15 -o "${dest}" "${url}" \
      || die "Failed to download ${url}"
  fi
}

compute_sha256() {
  local file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${file}" | awk '{print tolower($1)}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "${file}" | awk '{print tolower($1)}'
  else
    die "Neither sha256sum nor shasum is installed; refusing to install unverified binary."
  fi
}

verify_sha256() {
  local archive_path="$1"
  local checksums_path="$2"
  local archive_name="$3"
  local expected=""
  local actual=""

  expected="$(
    awk -v file="${archive_name}" '
      NF >= 2 {
        name = $2
        sub(/\r$/, "", name)
        sub(/^\*/, "", name)
        if (name == file) {
          print tolower($1)
          found++
        }
      }
      END {
        if (found != 1) exit 1
      }
    ' "${checksums_path}"
  )" || die "Could not find unique SHA-256 entry for ${archive_name} in SHA256SUMS"

  if ! [[ "${expected}" =~ ^[0-9a-f]{64}$ ]]; then
    die "Malformed SHA-256 digest for ${archive_name} in SHA256SUMS: ${expected}"
  fi

  actual="$(compute_sha256 "${archive_path}")"
  if ! [[ "${actual}" =~ ^[0-9a-f]{64}$ ]]; then
    die "Failed to compute SHA-256 digest for ${archive_path}"
  fi

  if [[ "${actual}" != "${expected}" ]]; then
    printf 'Error: SHA-256 checksum mismatch for %s\n' "${archive_name}" >&2
    printf '  expected: %s\n' "${expected}" >&2
    printf '  actual  : %s\n' "${actual}" >&2
    exit 1
  fi

  printf 'Verified SHA-256 (%s)\n' "${actual}"
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --version)
        [[ $# -ge 2 ]] || usage_err "--version requires a value"
        VERSION="$2"
        shift 2
        ;;
      --version=*)
        VERSION="${1#*=}"
        shift
        ;;
      --bin-dir)
        [[ $# -ge 2 ]] || usage_err "--bin-dir requires a value"
        BIN_DIR="$2"
        shift 2
        ;;
      --bin-dir=*)
        BIN_DIR="${1#*=}"
        shift
        ;;
      --base-url)
        [[ $# -ge 2 ]] || usage_err "--base-url requires a value"
        BASE_URL="$2"
        shift 2
        ;;
      --base-url=*)
        BASE_URL="${1#*=}"
        shift
        ;;
      --dry-run)
        DRY_RUN=1
        shift
        ;;
      -h|--help)
        print_help
        exit 0
        ;;
      *)
        usage_err "Unknown option: $1"
        ;;
    esac
  done
}

main() {
  parse_args "$@"

  if [[ -z "${BIN_DIR}" ]]; then
    die "Destination directory could not be determined (set --bin-dir or HOME)"
  fi
  if [[ "${BIN_DIR}" != "/" ]]; then
    BIN_DIR="${BIN_DIR%/}"
  fi

  local os=""
  local arch=""
  os="$(detect_os)"
  arch="$(detect_arch)"

  if [[ -z "${VERSION}" || "${VERSION}" == "latest" ]]; then
    if [[ -n "${BASE_URL}" ]]; then
      die "--version (or AGENT_FAST_VERSION) is required when using --base-url"
    fi
    VERSION="$(resolve_latest_version)"
  fi

  if [[ "${VERSION}" =~ ^[0-9] ]]; then
    VERSION="v${VERSION}"
  fi
  if [[ "${VERSION}" == *".."* ]] || ! [[ "${VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
    die "Invalid version tag: ${VERSION} (expected format vX.Y.Z)"
  fi

  local archive="agent-fast-${VERSION}-${os}-${arch}.tar.gz"
  local download_base=""
  local strict_https="1"
  if [[ -n "${BASE_URL}" ]]; then
    download_base="${BASE_URL%/}"
    strict_https="0"
  else
    download_base="https://github.com/${REPO}/releases/download/${VERSION}"
  fi

  local archive_url="${download_base}/${archive}"
  local checksums_url="${download_base}/SHA256SUMS"
  local target_path="${BIN_DIR}/${BIN_NAME}"

  if [[ "${DRY_RUN}" -eq 1 ]]; then
    printf '[dry-run] agent-fast installer\n'
    printf '  version   : %s\n' "${VERSION}"
    printf '  platform  : %s/%s\n' "${os}" "${arch}"
    printf '  archive   : %s\n' "${archive_url}"
    printf '  checksums : %s\n' "${checksums_url}"
    printf '  target    : %s\n' "${target_path}"
    exit 0
  fi

  require_cmd curl
  require_cmd tar
  require_cmd mktemp
  if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    die "Neither sha256sum nor shasum is installed; refusing to install unverified binary."
  fi

  local tmp_base="${TMPDIR:-/tmp}"
  tmp_base="${tmp_base%/}"
  TMP_DIR="$(mktemp -d "${tmp_base:-/tmp}/agent-fast-install.XXXXXX")"
  local archive_path="${TMP_DIR}/${archive}"
  local checksums_path="${TMP_DIR}/SHA256SUMS"

  printf 'Downloading %s (%s/%s)...\n' "${VERSION}" "${os}" "${arch}"
  download_file "${archive_url}" "${archive_path}" "${strict_https}"
  download_file "${checksums_url}" "${checksums_path}" "${strict_https}"

  verify_sha256 "${archive_path}" "${checksums_path}" "${archive}"

  local extract_dir="${TMP_DIR}/extract"
  mkdir -p "${extract_dir}"
  tar -xzf "${archive_path}" -C "${extract_dir}"

  local extracted_bin="${extract_dir}/agent-fast-${VERSION}-${os}-${arch}/${BIN_NAME}"
  if [[ ! -f "${extracted_bin}" || -L "${extracted_bin}" ]]; then
    die "Archive did not contain expected binary: agent-fast-${VERSION}-${os}-${arch}/${BIN_NAME}"
  fi

  mkdir -p "${BIN_DIR}"
  TMP_TARGET="$(mktemp "${BIN_DIR}/.${BIN_NAME}.tmp.XXXXXX")"
  cp "${extracted_bin}" "${TMP_TARGET}"
  chmod 755 "${TMP_TARGET}"
  mv -f "${TMP_TARGET}" "${target_path}"
  TMP_TARGET=""

  local installed_version=""
  installed_version="$("${target_path}" version)"
  printf 'Installed %s to %s\n' "${installed_version}" "${target_path}"

  local in_path=0
  case ":${PATH:-}:" in
    *":${BIN_DIR}:"*|*":${BIN_DIR}/:"*) in_path=1 ;;
  esac

  local bin_cmd="${BIN_NAME}"
  if [[ "${in_path}" -eq 0 ]]; then
    bin_cmd="${target_path}"
    printf '\nWarning: %s is not in your PATH.\n' "${BIN_DIR}"
    printf 'Add it to your shell profile (~/.zshrc or ~/.bashrc):\n'
    printf "  export PATH=\"%s:\$PATH\"\n" "${BIN_DIR}"
  fi

  printf '\nNext steps:\n'
  printf '  Google Antigravity (SessionStart snapshot + 2 eager MCP tools):\n'
  printf '    %s install-plugin --bin %s\n' "${bin_cmd}" "${target_path}"
  printf '\n  Other agents (SessionStart / SubagentStart hooks):\n'
  printf '    %s hook-config --agent claude     # merge into ~/.claude/settings.json\n' "${bin_cmd}"
  printf '    %s hook-config --agent codex      # merge into ~/.codex/hooks.json (then approve in Codex TUI Trust Gate)\n' "${bin_cmd}"
  printf '    %s hook-config --agent cursor     # merge into ~/.cursor/hooks.json\n' "${bin_cmd}"
  printf '    %s hook-config --agent qwen       # merge into ~/.qwen/settings.json\n' "${bin_cmd}"
  printf '    mkdir -p ~/.config/opencode/plugins && %s hook-config --agent opencode > ~/.config/opencode/plugins/agent-fast-snapshot.js\n' "${bin_cmd}"
}

main "$@"
