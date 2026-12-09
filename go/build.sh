#!/bin/bash
# 交叉编译 FileBridge：一条命令出齐 6 个平台。
# 需要 Go 1.25+（本仓库自带 .toolchain/go 时自动使用）。
set -euo pipefail
cd "$(dirname "$0")"

if [ -x "../.toolchain/go/bin/go" ]; then
  export PATH="$(cd ../.toolchain/go/bin && pwd):$PATH"
elif ! command -v go >/dev/null 2>&1; then
  echo "找不到 go。装一个：https://go.dev/dl/  或把工具链解压到 ../.toolchain/go" >&2
  exit 1
fi

# 构建缓存放项目里：沙箱/无家目录权限时也能编
export GOCACHE="$PWD/.gocache"
export GOTMPDIR="$PWD/.gotmp"
mkdir -p "$GOCACHE" "$GOTMPDIR"

# //go:embed static 需要构建时目录存在
rm -rf static
cp -r ../static ./static
trap 'rm -rf static' EXIT

mkdir -p ../dist
build() {
  local goos="$1" goarch="$2" out="$3"
  echo "  → ${goos}/${goarch}  ${out}"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -o "../dist/${out}" .
}

build darwin  arm64 filebridge-macos-arm64
build darwin  amd64 filebridge-macos-intel
build windows amd64 filebridge-windows-x64.exe
build windows arm64 filebridge-windows-arm64.exe
build linux   amd64 filebridge-linux-x64
build linux   arm64 filebridge-linux-arm64

echo
echo "完成，产物在 ../dist/"
ls -lh ../dist/
