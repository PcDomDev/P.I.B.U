#!/bin/sh
# Builds P.I.B.U. for Windows, Linux and macOS (pure Go, no C compiler needed).
# Output: dist/pibu-windows.zip, pibu-linux.zip, pibu-macos-arm64.zip, pibu-macos-intel.zip
# Needs: Go 1.24+ and zip (or python3). Set SKIP_TIDY=1 to build offline.
set -e
cd "$(dirname "$0")/.."
command -v go >/dev/null 2>&1 || { echo "Go is not installed: https://go.dev/dl/"; exit 1; }
[ -n "$SKIP_TIDY" ] || go mod tidy
rm -rf dist; mkdir -p dist

build() { CGO_ENABLED=0 GOOS="$1" GOARCH="$2" go build -trimpath -ldflags "$3" -o "$4" ./cmd/pibu; }

echo "== Windows"
d=dist/pibu-windows; mkdir -p "$d/pibu-data/ui"; cp ui/* "$d/pibu-data/ui/"
build windows amd64 "-H=windowsgui -s -w" "$d/pibu.exe"

echo "== Linux"
d=dist/pibu-linux; mkdir -p "$d/pibu-data/ui"; cp ui/* "$d/pibu-data/ui/"
build linux amd64 "-s -w" "$d/pibu"
cp packaging/linux/pibu.png packaging/linux/install-icon.sh "$d/"; chmod +x "$d/install-icon.sh"

for t in "arm64 macos-arm64" "amd64 macos-intel"; do
  set -- $t
  echo "== macOS ($1)"
  d="dist/pibu-$2"; app="$d/PIBU.app/Contents"
  mkdir -p "$app/MacOS" "$app/Resources/ui"
  build darwin "$1" "-s -w" "$app/MacOS/pibu"
  cp ui/* "$app/Resources/ui/"; cp assets/pibu.icns "$app/Resources/"
  cp packaging/macos/Info.plist "$app/"; cp packaging/macos/README.txt "$d/"
done

echo "== Packing"
cd dist
for d in */; do
  d="${d%/}"
  if command -v zip >/dev/null 2>&1; then zip -qr "$d.zip" "$d"; else python3 -m zipfile -c "$d.zip" "$d"; fi
done
echo "Done: $(ls *.zip | tr '\n' ' ')"
