#!/usr/bin/env bash
set -euo pipefail

# build-standalone.sh — Build Flutter web UI and embed into standalone Go binary
# Usage:
#   Single target (defaults to host OS/arch):
#     [VERSION=v1.0.0] [TARGET_OS=linux] [TARGET_ARCH=amd64] ./scripts/build-standalone.sh
#   All release targets (darwin/arm64, darwin/amd64, linux/amd64, linux/arm64, windows/amd64, windows/arm64):
#     [VERSION=v1.0.0] ./scripts/build-standalone.sh --all

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

BUILD_ALL=false
for arg in "$@"; do
  case "${arg}" in
    --all)
      BUILD_ALL=true
      ;;
    -h|--help)
      sed -n '4,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      echo "Error: Unknown argument '${arg}'. Use --all or --help." >&2
      exit 1
      ;;
  esac
done

if command -v flutter >/dev/null 2>&1; then
  FLUTTER_BIN="$(command -v flutter)"
elif [[ -x "/Users/Shared/flutter/bin/flutter" ]]; then
  FLUTTER_BIN="/Users/Shared/flutter/bin/flutter"
else
  echo "Error: 'flutter' was not found in PATH or at /Users/Shared/flutter/bin/flutter." >&2
  echo "Please install Flutter or add it to your PATH and try again." >&2
  exit 1
fi

if ! command -v go >/dev/null 2>&1; then
  echo "Error: 'go' was not found in PATH." >&2
  exit 1
fi

echo "==> 1. Building Flutter web app (release)..."
(
  cd "${REPO_DIR}/client"
  "${FLUTTER_BIN}" build web --release
)

echo "==> 2. Copying web build to backend/server/dist..."
DIST_DIR="${REPO_DIR}/backend/server/dist"
mkdir -p "${DIST_DIR}"
rm -rf "${DIST_DIR:?}"/*
cp -r "${REPO_DIR}/client/build/web"/* "${DIST_DIR}/"

VERSION="${VERSION:-$(git -C "${REPO_DIR}" describe --tags --always 2>/dev/null || echo "v0.1.0")}"
VERSION="${VERSION#backend/}"
[[ "${VERSION}" =~ ^v ]] || VERSION="v${VERSION}"

BUILD_DIR="${REPO_DIR}/build"
mkdir -p "${BUILD_DIR}"

ext_for_os() {
  if [[ "$1" == "windows" ]]; then
    echo ".exe"
  fi
}

link_alias() {
  local target_os="$1"
  local target_arch="$2"
  local ext
  ext="$(ext_for_os "${target_os}")"
  local platform_dir="${BUILD_DIR}/${target_os}"
  local versioned_name="versionradar-${VERSION}-${target_os}-${target_arch}${ext}"
  ln -sf "${versioned_name}" "${platform_dir}/versionradar${ext}"
}

build_target() {
  local target_os="$1"
  local target_arch="$2"
  local ext
  ext="$(ext_for_os "${target_os}")"

  local platform_dir="${BUILD_DIR}/${target_os}"
  mkdir -p "${platform_dir}"

  local versioned_name="versionradar-${VERSION}-${target_os}-${target_arch}${ext}"
  local output_abs="${platform_dir}/${versioned_name}"

  echo "==> 3. Building Go standalone binary (${VERSION}, ${target_os}/${target_arch})..."
  (
    cd "${REPO_DIR}/backend"
    CGO_ENABLED=0 GOOS="${target_os}" GOARCH="${target_arch}" go build -ldflags="-s -w" -o "${output_abs}" ./cmd/server
  )

  local binary_size
  binary_size="$(du -h "${output_abs}" | awk '{print $1}')"
  echo "✓ Built ${target_os}/${target_arch}: ${output_abs} (${binary_size})"
}

HOST_OS="$(go env GOOS)"
HOST_ARCH="$(go env GOARCH)"

if [[ "${BUILD_ALL}" == "true" ]]; then
  TARGETS=(
    "darwin:arm64"
    "darwin:amd64"
    "linux:amd64"
    "linux:arm64"
    "windows:amd64"
    "windows:arm64"
  )

  PIDS=()
  for target in "${TARGETS[@]}"; do
    os="${target%%:*}"
    arch="${target##*:}"
    build_target "${os}" "${arch}" &
    PIDS+=("$!")
  done

  FAILED=0
  for pid in "${PIDS[@]}"; do
    if ! wait "${pid}"; then
      FAILED=1
    fi
  done

  if [[ "${FAILED}" -ne 0 ]]; then
    echo "Error: One or more target builds failed." >&2
    exit 1
  fi

  if [[ "${HOST_OS}" == "darwin" ]]; then
    link_alias "darwin" "${HOST_ARCH}"
  else
    link_alias "darwin" "arm64"
  fi
  if [[ "${HOST_OS}" == "linux" ]]; then
    link_alias "linux" "${HOST_ARCH}"
  else
    link_alias "linux" "amd64"
  fi
  if [[ "${HOST_OS}" == "windows" ]]; then
    link_alias "windows" "${HOST_ARCH}"
  else
    link_alias "windows" "amd64"
  fi

  echo ""
  echo "✓ Built all standalone binaries successfully!"
  echo "  Version: ${VERSION}"
  echo "  Output:  ${BUILD_DIR}/{darwin,linux,windows}/"
else
  TARGET_OS="${TARGET_OS:-${HOST_OS}}"
  TARGET_ARCH="${TARGET_ARCH:-${HOST_ARCH}}"
  build_target "${TARGET_OS}" "${TARGET_ARCH}"
  link_alias "${TARGET_OS}" "${TARGET_ARCH}"

  EXT="$(ext_for_os "${TARGET_OS}")"
  echo ""
  echo "✓ Built standalone binary successfully!"
  echo "  Version: ${VERSION}"
  echo "  Path:    ${BUILD_DIR}/${TARGET_OS}/versionradar-${VERSION}-${TARGET_OS}-${TARGET_ARCH}${EXT}"
  echo "  Alias:   ${BUILD_DIR}/${TARGET_OS}/versionradar${EXT}"
fi
