#!/bin/bash
# Builds FreedomClips.exe for Windows from Linux.  Usage: ./build.sh [build number]
# Needs Go, gcc, curl, zip, unzip and binutils-mingw-w64-x86-64.
set -e
cd "$(dirname "$0")"
N=${1:-0}
CPP=$(mktemp); printf '#!/bin/sh\nexec gcc -E -xc -DRC_INVOKED "$@"\n' > "$CPP"; chmod +x "$CPP"
sed "s/0,2,0,0/0,1,$N,0/;s/PRODUCTVERSION 0,2,0,0/PRODUCTVERSION 0,1,$N,0/;s/\"0\.2\.0\"/\"0.1.$N\"/" app.rc > app.tmp.rc
x86_64-w64-mingw32-windres --preprocessor="$CPP" app.tmp.rc -O coff -o rsrc_windows_amd64.syso
rm -f app.tmp.rc "$CPP"
# The video engine and noise filter go inside the exe, so it's one file with nothing else to install.
for F in hdrcap.exe reactions.dll clipnoise.dll; do
  grep -q "$(sha256sum engine/$F | cut -c1-64)" update.go || { echo "engine/$F changed: put its new size and checksum in update.go"; exit 1; }
done
if [ ! -f pack/engine.zip ] || [ engine/hdrcap.exe -nt pack/engine.zip ] || [ engine/reactions.dll -nt pack/engine.zip ]; then
  mkdir -p pack
  T=$(mktemp -d)
  curl -fsSL -o "$T/ff.zip" https://github.com/GyanD/codexffmpeg/releases/download/8.0.1/ffmpeg-8.0.1-essentials_build.zip
  echo "e2aaeaa0fdbc397d4794828086424d4aaa2102cef1fb6874f6ffd29c0b88b673  $T/ff.zip" | sha256sum -c
  unzip -q -j "$T/ff.zip" '*/bin/ffmpeg.exe' -d "$T"
  (cd engine && zip -q -9 "$T/engine.zip" clipnoise.dll hdrcap.exe reactions.dll)
  (cd "$T" && zip -q -9 engine.zip ffmpeg.exe)
  mv "$T/engine.zip" pack/engine.zip
fi
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui -X main.build=$N" -o dist/FreedomClips.exe .
echo "built dist/FreedomClips.exe (build $N)"
