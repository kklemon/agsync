#!/bin/sh
set -eu

REPO="kklemon/agsync"
BIN_NAME="${AGSYNC_BIN:-agsync}"
VERSION="${AGSYNC_VERSION:-}"
INSTALL_DIR="${AGSYNC_INSTALL_DIR:-}"

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "error: required command '$1' not found" >&2
    exit 1
  fi
}

detect_os() {
  case "$(uname -s)" in
    Darwin) echo "darwin" ;;
    Linux)  echo "linux" ;;
    *)
      echo "error: unsupported OS '$(uname -s)' (supported: macOS, Linux)" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64)  echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *)
      echo "error: unsupported architecture '$(uname -m)' (supported: amd64, arm64)" >&2
      exit 1
      ;;
  esac
}

resolve_latest_version() {
  url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")
  tag="${url##*/}"
  if [ -z "$tag" ] || [ "$tag" = "latest" ] || [ "$tag" = "releases" ]; then
    echo "error: could not determine latest release version for ${REPO}" >&2
    exit 1
  fi
  echo "$tag"
}

verify_checksum() {
  archive_path="$1"
  archive_name="$2"
  checksums_path="$3"

  expected=$(awk -v f="$archive_name" '$2 == f { print $1 }' "$checksums_path")
  if [ -z "$expected" ]; then
    echo "warning: checksum entry for ${archive_name} not found; skipping verification" >&2
    return 0
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$archive_path" | awk '{ print $1 }')
  elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$archive_path" | awk '{ print $1 }')
  else
    echo "warning: neither sha256sum nor shasum found; skipping checksum verification" >&2
    return 0
  fi

  if [ "$actual" != "$expected" ]; then
    echo "error: checksum mismatch for ${archive_name}" >&2
    echo "  expected: ${expected}" >&2
    echo "  actual:   ${actual}" >&2
    exit 1
  fi
}

main() {
  need_cmd curl
  need_cmd tar

  os=$(detect_os)
  arch=$(detect_arch)

  if [ -z "$VERSION" ]; then
    VERSION=$(resolve_latest_version)
  fi

  if [ -z "$INSTALL_DIR" ]; then
    if [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
      INSTALL_DIR="/usr/local/bin"
    else
      INSTALL_DIR="${HOME}/.local/bin"
    fi
  fi

  archive="${BIN_NAME}_${VERSION}_${os}_${arch}.tar.gz"
  base_url="https://github.com/${REPO}/releases/download/${VERSION}"

  tmpdir=$(mktemp -d)
  trap 'rm -rf "$tmpdir"' EXIT

  echo "Downloading ${BIN_NAME} ${VERSION} (${os}/${arch})..."
  curl -fsSL "${base_url}/${archive}" -o "${tmpdir}/${archive}"

  if curl -fsSL "${base_url}/checksums.txt" -o "${tmpdir}/checksums.txt" 2>/dev/null; then
    verify_checksum "${tmpdir}/${archive}" "$archive" "${tmpdir}/checksums.txt"
  fi

  tar -xzf "${tmpdir}/${archive}" -C "$tmpdir"

  mkdir -p "$INSTALL_DIR"
  if [ -w "$INSTALL_DIR" ]; then
    install -m 755 "${tmpdir}/${BIN_NAME}" "${INSTALL_DIR}/${BIN_NAME}"
  elif command -v sudo >/dev/null 2>&1; then
    sudo install -m 755 "${tmpdir}/${BIN_NAME}" "${INSTALL_DIR}/${BIN_NAME}"
  else
    echo "error: ${INSTALL_DIR} is not writable and sudo is unavailable" >&2
    exit 1
  fi

  echo "Installed ${BIN_NAME} to ${INSTALL_DIR}/${BIN_NAME}"
  "${INSTALL_DIR}/${BIN_NAME}" version || true

  case ":${PATH}:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
      echo ""
      echo "Note: ${INSTALL_DIR} is not in your PATH. Add it with:"
      echo "  export PATH=\"${INSTALL_DIR}:\$PATH\""
      ;;
  esac
}

main "$@"
