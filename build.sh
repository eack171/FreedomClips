#!/bin/bash
# Builds FreedomClips.exe for Windows from Linux.  Usage: ./build.sh [build number]
# Needs Go, gcc and binutils-mingw-w64-x86-64.
set -e
cd "$(dirname "$0")"
N=${1:-0}
CPP=$(mktemp); printf '#!/bin/sh\nexec gcc -E -xc -DRC_INVOKED "$@"\n' > "$CPP"; chmod +x "$CPP"
sed "s/0,2,0,0/0,1,$N,0/;s/PRODUCTVERSION 0,2,0,0/PRODUCTVERSION 0,1,$N,0/;s/\"0\.2\.0\"/\"0.1.$N\"/" app.rc > app.tmp.rc
x86_64-w64-mingw32-windres --preprocessor="$CPP" app.tmp.rc -O coff -o rsrc_windows_amd64.syso
rm -f app.tmp.rc "$CPP"
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui -X main.build=$N" -o dist/FreedomClips.exe .
echo "built dist/FreedomClips.exe (build $N)"
