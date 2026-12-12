#!/bin/sh
# Adds P.I.B.U. with its icon to your application menu (current user only).
# Run once from this folder: ./install-icon.sh   (run again if you move the folder)
set -e
DIR="$(cd "$(dirname "$0")" && pwd)"
mkdir -p "$HOME/.local/share/icons/hicolor/256x256/apps" "$HOME/.local/share/applications"
cp "$DIR/pibu.png" "$HOME/.local/share/icons/hicolor/256x256/apps/pibu.png"
cat > "$HOME/.local/share/applications/pibu.desktop" <<EOF
[Desktop Entry]
Type=Application
Name=P.I.B.U.
Comment=Encrypted file transfer without the cloud
Exec="$DIR/pibu"
Icon=pibu
Terminal=false
Categories=Network;FileTransfer;
EOF
chmod +x "$DIR/pibu"
command -v update-desktop-database >/dev/null 2>&1 && update-desktop-database "$HOME/.local/share/applications" || true
echo "Done. Find P.I.B.U. in your application menu."
