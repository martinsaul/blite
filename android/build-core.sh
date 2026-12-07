#!/bin/sh
# Builds the Go core (mobile/blitecore) into app/libs/blitecore.aar with
# gomobile. Needs ANDROID_HOME and an NDK (ANDROID_NDK_HOME).
# TARGETS defaults to arm64, 32-bit arm (armeabi-v7a, for the Play bundle's
# older phones) and x86_64 (the emulator, Chromebooks).
#
# The core's build number is the desktop build of the tree it is cut from:
# the protocol level servers and peers gate features on. Releases stamp it
# with a BUILD file, so without one we take the newest changelog entry, not
# version.sh's commit count, which runs ahead of the released numbers.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
targets=${TARGETS:-android/arm64,android/arm,android/amd64}
mkdir -p "$here/app/libs"
eval "$("$here/../scripts/version.sh" | head -1)" # APP_VERSION BUILD BUILD_DATE
if [ ! -f "$here/../BUILD" ]; then
	BUILD=$(sed -n 's/^ *"build": *\([0-9]*\),*$/\1/p' "$here/../internal/changelog/changelog.json" | head -1)
fi
case "$BUILD" in
'' | *[!0-9]*) echo "build-core.sh: bad build number '$BUILD'" >&2; exit 1 ;;
esac
cd "$here/../mobile"
# gomobile and gobind come from mobile/go.mod's tool directive; gomobile
# looks for gobind on PATH.
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go build -o "$bin/gobind" golang.org/x/mobile/cmd/gobind
go build -o "$bin/gomobile" golang.org/x/mobile/cmd/gomobile
PATH="$bin:$PATH"
# -checklinkname=0: pion's ICE uses github.com/wlynxg/anet, which links to
# net.zoneCache (net.Interfaces is blocked for apps since Android 11).
gomobile bind -target "$targets" -androidapi 29 -javapkg io.saul.blite.core -trimpath \
	-ldflags "-s -w -checklinkname=0 -X blite/mobile/blitecore.build=$BUILD -X 'blite/mobile/blitecore.buildDate=$BUILD_DATE'" \
	-o "$here/app/libs/blitecore.aar" ./blitecore
rm -f "$here/app/libs/blitecore-sources.jar"
echo "core build $BUILD ($BUILD_DATE)"
ls -l "$here/app/libs/blitecore.aar"
