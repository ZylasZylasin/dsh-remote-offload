#!/usr/bin/env bash
# 一键构建 Windows 产物（可从 Linux / macOS 交叉编译）。
# 输出：dist/dsh-remote-v<版本>.exe（绿色版）、dist/dsh-remote-setup-v<版本>.exe（安装器）
set -euo pipefail
cd "$(dirname "$0")"

VERSION="$(grep -oE 'Version[[:space:]]*=[[:space:]]*"[0-9]+\.[0-9]+\.[0-9]+"' strong-side/src/config.go | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+')"
if [ -z "$VERSION" ]; then
  echo "错误：无法从 strong-side/src/config.go 解析版本号" >&2
  exit 1
fi
echo "版本：$VERSION"

command -v go >/dev/null 2>&1 || { echo "错误：未找到 go，请安装 Go 1.21+" >&2; exit 1; }
export PATH="$PATH:$(go env GOPATH)/bin"
if ! command -v rsrc >/dev/null 2>&1; then
  echo "未找到 rsrc，正在安装（生成 Win32 清单资源需要它）…"
  go install github.com/akavel/rsrc@latest
fi

mkdir -p dist
export GOOS=windows GOARCH=amd64 CGO_ENABLED=0

echo "[1/2] 构建安装器（内含主程序）…"
( cd strong-side/installer && ./build.sh "$(cd ../../dist && pwd)/dsh-remote-setup-v$VERSION.exe" )

echo "[2/2] 构建绿色版主程序…"
( cd strong-side/src && go build -trimpath -ldflags "-s -w -H=windowsgui" -o "$(cd ../../dist && pwd)/dsh-remote-v$VERSION.exe" . )

echo
echo "完成："
ls -lh dist/*.exe
