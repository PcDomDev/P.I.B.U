@echo off
rem Builds the Windows version: dist\pibu-windows.zip  (needs Go 1.24+; set SKIP_TIDY=1 to build offline)
rem Linux/macOS builds: run scripts/build-desktop.sh (Git Bash or WSL) or use GitHub Actions.
setlocal
cd /d "%~dp0.."
where go >nul 2>&1 || (echo Go is not installed: https://go.dev/dl/ & exit /b 1)
if not defined SKIP_TIDY (go mod tidy || exit /b 1)
if exist dist rmdir /s /q dist
mkdir dist\pibu-windows\pibu-data\ui
copy /y ui\* dist\pibu-windows\pibu-data\ui\ >nul
set CGO_ENABLED=0
set GOOS=windows
set GOARCH=amd64
go build -trimpath -ldflags "-H=windowsgui -s -w" -o dist\pibu-windows\pibu.exe .\cmd\pibu || exit /b 1
powershell -NoProfile -Command "Compress-Archive -Path 'dist\pibu-windows' -DestinationPath 'dist\pibu-windows.zip' -Force" || exit /b 1
echo.
echo Done: dist\pibu-windows.zip
