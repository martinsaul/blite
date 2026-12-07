# The Android app

Bellion Share for Android is a watch-only app: it creates and joins rooms
and shows the screens people share, but doesn't share its own. Its core is
the desktop's Go code (signaling, the WebRTC mesh, identity, end-to-end
encryption), bound with gomobile; the app around it is Kotlin and Jetpack
Compose, and video is decoded with Android's MediaCodec.

- `mobile/blitecore`: the Go facade the app calls (its own Go module,
  `mobile/go.mod`, so the desktop's cgo dependencies stay out).
- `android/`: the Gradle project. `android/build-core.sh` builds the Go
  core into `android/app/libs/blitecore.aar`.

## Building from source

You need:

- Go 1.26 (gomobile and gobind come from `mobile/go.mod`'s tool directive,
  nothing to install).
- The Android SDK with platform 36, and the NDK.
- JDK 17 or newer.

```bash
export ANDROID_HOME=$HOME/Android/Sdk
export ANDROID_NDK_HOME=$ANDROID_HOME/ndk/<version>

# The Go core: android/app/libs/blitecore.aar (arm64, armeabi-v7a, x86_64;
# TARGETS=android/arm64 for a phone-only build).
android/build-core.sh

cd android
gradle wrapper --gradle-version 9.3.1                # once: the wrapper jar isn't in the repo
./gradlew assembleDebug                              # a debug APK
./gradlew assembleRelease -Pblite.abis=arm64-v8a     # an unsigned release APK
./gradlew bundleRelease -Pblite.abis=arm64-v8a,armeabi-v7a,x86_64   # a bundle
```

Gradle writes its output under `android/app/build/` (or
`$BLITE_ANDROID_BUILD_DIR/gradle/app/` when that is set, see
`android/build.gradle.kts`), e.g. `outputs/apk/debug/app-debug.apk`.
Install it with `adb install -r <apk>`.

Release builds are unsigned: sign them with your own key (`apksigner`, or a
signing config of your own). Keystores, `keystore.properties`,
`google-services.json` and `local.properties` are git-ignored; keep them
out of the repository.

The core announces the desktop build it was cut from (the newest
`internal/changelog/changelog.json` entry, or the `BUILD` file of a
release); servers and peers gate protocol features on it, so build the core
from the same tree as the desktop you test against.

## Tests

```bash
cd mobile && go test -short ./...    # the facade
cd mobile && go test ./...           # also joins a local desktop sharer: needs
                                     # the desktop's build dependencies (GStreamer)
cd android && ./gradlew :app:testDebugUnitTest
```
