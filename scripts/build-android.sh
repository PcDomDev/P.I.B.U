#!/bin/sh
# Builds the Android app: dist/pibu-android.apk (debug-signed, installable)
# Needs: Go 1.24+, JDK 17, Android SDK + NDK (see docs/BUILDING.md). No Gradle install needed.
set -e
cd "$(dirname "$0")/.."
fail() { echo "[x] $1"; exit 1; }
command -v go >/dev/null 2>&1 || fail "Go is not installed: https://go.dev/dl/"
command -v java >/dev/null 2>&1 || fail "JDK 17 not found. Install it or set JAVA_HOME."

SDK="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}"
[ -n "$SDK" ] || { [ -d "$HOME/Android/Sdk" ] && SDK="$HOME/Android/Sdk"; }
[ -n "$SDK" ] || { [ -d "$HOME/Library/Android/sdk" ] && SDK="$HOME/Library/Android/sdk"; }
[ -d "$SDK/platforms" ] || fail "Android SDK not found. Install Android Studio or set ANDROID_HOME."
NDK="$(ls -d "$SDK"/ndk/* 2>/dev/null | sort | tail -1)"
[ -n "$NDK" ] || fail "Android NDK not found. Android Studio > SDK Manager > SDK Tools > NDK (Side by side)."
export ANDROID_HOME="$SDK" ANDROID_NDK_HOME="$NDK"
export PATH="$PATH:$(go env GOPATH)/bin"

echo "== Go engine -> .aar"
[ -n "$SKIP_TIDY" ] || go mod tidy
go get golang.org/x/mobile@latest
go get golang.org/x/mobile/bind
go install golang.org/x/mobile/cmd/gomobile@latest
gomobile init
mkdir -p android/app/libs android/app/src/main/assets/ui
gomobile bind -target=android -androidapi 29 -javapkg=dev.pcdomdev.pibu -o android/app/libs/pibu.aar ./bridge

echo "== Interface -> app assets"
cp ui/index.html ui/nunito.woff2 ui/icon.png android/app/src/main/assets/ui/
echo "sdk.dir=$SDK" > android/local.properties

echo "== Gradle"
(cd android && sh ./gradlew assembleDebug)
mkdir -p dist
cp android/app/build/outputs/apk/debug/app-debug.apk dist/pibu-android.apk
echo "Done: dist/pibu-android.apk"
