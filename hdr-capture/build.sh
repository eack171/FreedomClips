#!/bin/bash
# Rebuilds engine/hdrcap.exe.  Needs gcc-mingw-w64-x86-64.
cd "$(dirname "$0")" && x86_64-w64-mingw32-gcc -O2 -s -Wall -Wno-unused-value -Wno-misleading-indentation hdrcap.c -o ../engine/hdrcap.exe -ld3d11 -ldxgi -ld3dcompiler_47 -lwinmm -luser32 -static-libgcc
