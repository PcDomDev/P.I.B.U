@echo off
rem Builds the Android app: dist\pibu-android.apk  (debug-signed, installable)
rem Needs: Go 1.24+, JDK 17 (Android Studio includes one), Android SDK + NDK. See docs\BUILDING.md
setlocal enableextensions
cd /d "%~dp0.."
echo === P.I.B.U. Android build ===

where go >nul 2>&1 || (echo [x] Go is not installed: https://go.dev/dl/ & exit /b 1)

if not defined JAVA_HOME if exist "%ProgramFiles%\Android\Android Studio\jbr" set "JAVA_HOME=%ProgramFiles%\Android\Android Studio\jbr"
if not defined JAVA_HOME (echo [x] JDK 17 not found. Install Android Studio or set JAVA_HOME. & exit /b 1)

if not defined ANDROID_HOME if defined ANDROID_SDK_ROOT set "ANDROID_HOME=%ANDROID_SDK_ROOT%"
if not defined ANDROID_HOME set "ANDROID_HOME=%LOCALAPPDATA%\Android\Sdk"
if not exist "%ANDROID_HOME%\platforms" echo [x] Android SDK not found: %ANDROID_HOME% - install Android Studio or set ANDROID_HOME. & exit /b 1

set "NDK="
for /f "delims=" %%d in ('dir /b /ad /o:n "%ANDROID_HOME%\ndk" 2^>nul') do set "NDK=%ANDROID_HOME%\ndk\%%d"
if not defined NDK echo [x] Android NDK not found. Android Studio: SDK Manager - SDK Tools - NDK Side by side. & exit /b 1
set "ANDROID_NDK_HOME=%NDK%"

for /f "delims=" %%i in ('go env GOPATH') do set "PATH=%PATH%;%%i\bin"

echo.
echo == Go engine to .aar
if not defined SKIP_TIDY (go mod tidy || exit /b 1)
go get golang.org/x/mobile@latest || exit /b 1
go get golang.org/x/mobile/bind || exit /b 1
go install golang.org/x/mobile/cmd/gomobile@latest || exit /b 1
gomobile init || exit /b 1
if not exist android\app\libs mkdir android\app\libs
if not exist android\app\src\main\assets\ui mkdir android\app\src\main\assets\ui
gomobile bind -target=android -androidapi 29 -javapkg=dev.pcdomdev.pibu -o android\app\libs\pibu.aar .\bridge || exit /b 1

echo.
echo == Interface to app assets
copy /y ui\index.html android\app\src\main\assets\ui\ >nul
copy /y ui\nunito.woff2 android\app\src\main\assets\ui\ >nul
copy /y ui\icon.png android\app\src\main\assets\ui\ >nul
set "SDKP=%ANDROID_HOME:\=/%"
> android\local.properties echo sdk.dir=%SDKP%

echo.
echo == Gradle
pushd android
call gradlew.bat assembleDebug || (popd & exit /b 1)
popd
if not exist dist mkdir dist
copy /y android\app\build\outputs\apk\debug\app-debug.apk dist\pibu-android.apk >nul
echo.
echo Done: dist\pibu-android.apk
