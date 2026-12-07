#!/usr/bin/env bash
# Builds the update helper (molt-swap, windows-amd64 and linux-amd64) and the
# Windows installer (BellionShare-Setup.exe) from third_party/.
#   scripts/build-helpers.sh [out-dir]
# The installer gets the official settings from $BLITE_BUILD_ENV (the release
# workflow sets it to release/bellion.env) and the app's icon, and installs
# from $BLITE_DEFAULT_CHANNEL (beta if unset; the release workflow sets it from
# the tag, so a stable release's installer installs stable). Needs
# x86_64-w64-mingw32-windres (for the icon). Pure Go, no cgo: -trimpath and
# fixed ldflags keep the output reproducible.
set -euo pipefail
cd "$(dirname "$0")/.."
out=${1:-dist/helpers}
eval "$(scripts/version.sh)"
[ -n "${BLITE_BUILD_ENV:-}" ] || { echo "BLITE_BUILD_ENV is not set (the installer needs the update URL and keys)" >&2; exit 1; }
set -a; . "$BLITE_BUILD_ENV"; set +a
: "${BLITE_UPDATE_URL:?}" "${BLITE_UPDATE_KEYS:?}"

rm -rf "$out" && mkdir -p "$out"
export CGO_ENABLED=0 GOARCH=amd64
build() { go build -trimpath -buildvcs=false "$@"; }

swap="-s -w -X main.version=$APP_VERSION+$BUILD"
GOOS=linux build -ldflags "$swap" -o "$out/molt-swap_${APP_VERSION}-${BUILD}_linux-amd64" ./third_party/molt-swap
GOOS=windows build -ldflags "$swap" -o "$out/molt-swap_${APP_VERSION}-${BUILD}_windows-amd64.exe" ./third_party/molt-swap

# The installer carries blite-guard's icon and version info.
syso=third_party/molt-setup/rsrc_windows_amd64.syso
trap 'rm -f "$syso"; scripts/winres.sh clean' EXIT
scripts/winres.sh "$APP_VERSION" "$BUILD"
cp cmd/blite-guard/rsrc_windows_amd64.syso "$syso"
GOOS=windows build -o "$out/BellionShare-Setup.exe" -ldflags "-H=windowsgui -s -w \
  -X main.appID=blite -X 'main.displayName=Bellion Share' -X 'main.publisher=Bellion Share' \
  -X main.channel=${BLITE_DEFAULT_CHANNEL:-beta} -X main.baseURL=$BLITE_UPDATE_URL -X main.trustedKeys=$BLITE_UPDATE_KEYS \
  -X main.exe=blite-guard.exe -X 'main.hookExe=bin\blite.exe' \
  -X main.postInstall=-register -X main.preUninstall=-unregister -X main.version=$APP_VERSION+$BUILD" ./third_party/molt-setup
ls -l "$out"
