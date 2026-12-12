@echo off
rem Builds and starts P.I.B.U. for development (Windows).
setlocal
cd /d "%~dp0.."
if not defined SKIP_TIDY (go mod tidy || exit /b 1)
mkdir dist\dev\pibu-data\ui 2>nul
copy /y ui\* dist\dev\pibu-data\ui\ >nul
go build -o dist\dev\pibu.exe .\cmd\pibu || exit /b 1
start "" dist\dev\pibu.exe
