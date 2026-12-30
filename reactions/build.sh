#!/bin/bash
# Rebuilds engine/reactions.dll.  Needs gcc-mingw-w64-x86-64.
# weights.bin comes from: python3 convert.py yamnet.pth weights.bin
#   (https://github.com/w-hc/torch_audioset/releases/download/v0.1/yamnet.pth)
cd "$(dirname "$0")" && x86_64-w64-mingw32-gcc -O3 -s -Wall -shared -static-libgcc reactions.c -o ../engine/reactions.dll
