# Building

All builds start from the repository root. Scripts run `go mod tidy` first (needs internet); set `SKIP_TIDY=1` to skip it.

## Desktop (Windows, Linux, macOS)

Pure Go, no C compiler. Needs [Go 1.24+](https://go.dev/dl/).

| System | Command | Output |
|---|---|---|
| Windows | `scripts\build-desktop.bat` | `dist\pibu-windows.zip` |
| Linux / macOS (or Git Bash / WSL) | `./scripts/build-desktop.sh` | `dist/pibu-windows.zip`, `pibu-linux.zip`, `pibu-macos-arm64.zip`, `pibu-macos-intel.zip` |

The Windows icon is embedded from `cmd/pibu/rsrc_windows_amd64.syso`. To regenerate it from `assets/pibu.ico`: `go install github.com/akavel/rsrc@latest`, then `rsrc -arch amd64 -ico assets/pibu.ico -o cmd/pibu/rsrc_windows_amd64.syso`.

Run during development: `scripts\dev.bat` or `./scripts/dev.sh` (builds to `dist/dev` with the `pibu-data/ui` folder next to the binary).

## Android

Output: `dist/pibu-android.apk` (debug-signed, installable). No separate Gradle install: the project ships the Gradle wrapper.

Prerequisites:

1. [Go 1.24+](https://go.dev/dl/)
2. [Android Studio](https://developer.android.com/studio) (includes JDK 17 and the SDK manager). In **SDK Manager** install: *Android SDK Platform 34*, *SDK Build-Tools 34*, and under **SDK Tools** *NDK (Side by side)*.
3. Optional environment variables: `ANDROID_HOME` (default `%LOCALAPPDATA%\Android\Sdk`, `~/Android/Sdk` or `~/Library/Android/sdk`), `JAVA_HOME`.

Run `scripts\build-android.bat` (Windows) or `./scripts/build-android.sh`. The script: finds SDK/NDK/JDK → `gomobile bind` builds `android/app/libs/pibu.aar` from [`bridge/`](../bridge/) → copies [`ui/`](../ui/) into the app assets → `gradlew assembleDebug`.

Troubleshooting:

- *NDK not found*: install it in SDK Manager (the script uses the newest folder in `<sdk>/ndk`).
- *`gomobile: command not found`*: add `%GOPATH%\bin` (`$(go env GOPATH)/bin`) to PATH; the scripts do this for their own run.
- *Kotlin compile error*: open the `android/` folder in Android Studio to see the full message; the Go side is covered by tests, the Kotlin shell is not.
- *App installs but shows a blank page*: make sure `android/app/src/main/assets/ui/` contains `index.html` (the script copies it).

## GitHub Actions

[`.github/workflows/build.yml`](../.github/workflows/build.yml) runs the tests and builds the desktop zips and the APK on every push. The files are published to **Releases** (kept permanently, unlike workflow artifacts that expire after 90 days): every push to `main` refreshes the pre-release *Latest build*, and pushing a tag such as `v1.0.0` creates a numbered release:

```
git tag v1.0.0 && git push origin v1.0.0
```

## Tests

```
go test ./core ./bridge
```
