#!/usr/bin/env bash
# 编译内嵌 Tailscale 的 AAR（tsnet 用户态 netstack，不占 VpnService）。
#
#   SRC=<含 tailnet/ 与 go.mod 的目录> OUT=<输出 tailnet.aar> ./build-tailnet-aar.sh
#
# 前置：Go ≥ 1.27（tsnet 的 go.mod 要求）、Android NDK、gomobile。
# -target 同时出 arm64（真机）与 amd64（模拟器）；只出 arm64 会让 x86_64 AVD 上开关置灰。
# -ldflags 里的 max-page-size=16384 是 NDK 27+ / Android 16 的 16 KB page 硬要求，去掉会加载失败。
set -euo pipefail

GO_ROOT="${GO_ROOT:-$HOME/opt/go1.27.1}"
SRC="${SRC:?需要 SRC=含 tailnet/ 与 go.mod 的目录}"
OUT="${OUT:-$(pwd)/app/libs/tailnet.aar}"
NDK="${ANDROID_NDK_HOME:-$HOME/Android/Sdk/ndk/29.0.13846066}"

export GOROOT="$GO_ROOT"
export PATH="$GO_ROOT/bin:$HOME/go/bin:$PATH"
export GOPATH="$HOME/go"
export ANDROID_HOME="${ANDROID_HOME:-$HOME/Android/Sdk}"
export ANDROID_NDK_HOME="$NDK"
export CGO_ENABLED=1

cd "$SRC"
# gomobile 要求 go.mod 里有 tool 指令，否则直接拒绝运行。
go get -tool golang.org/x/mobile/cmd/gobind
gomobile init

mkdir -p "$(dirname "$OUT")"
gomobile bind \
  -target android/arm64,android/amd64 \
  -androidapi 26 \
  -tags android \
  -ldflags "-linkmode=external -extldflags=-Wl,-z,max-page-size=16384" \
  -o "$OUT" ./tailnet

ls -lh "$OUT"
echo "OK: $OUT"
echo "内含 ABI："
unzip -l "$OUT" | grep '\.so' || true
