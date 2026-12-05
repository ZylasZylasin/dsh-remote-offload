#!/usr/bin/env bash
# 构建 DSH Remote 安装器（内含主程序）。
#
# 用法：./build.sh [输出路径]
#   默认输出 ./dsh-remote-setup.exe
#
# 顺序很重要：先编主程序，拷进 payload/，再编译安装器 —— 主程序是
# go:embed 进安装器的，缺文件时安装器编译会直接失败（不会发出残缺包）。
#
# Win32 清单（DPI 感知、common controls v6、longPath）通过 .syso 资源嵌入。
# .syso 是构建产物、不随仓库提交，这里用 rsrc 从 app.manifest 现场生成：
#   go install github.com/akavel/rsrc@latest
set -euo pipefail
cd "$(dirname "$0")"

OUT="${1:-dsh-remote-setup.exe}"
export GOOS=windows GOARCH=amd64 CGO_ENABLED=0

# 在指定目录（含 app.manifest）生成 rsrc_windows_amd64.syso
gen_syso() {
  local dir="$1"
  if command -v rsrc >/dev/null 2>&1; then
    ( cd "$dir" && rsrc -manifest app.manifest -o rsrc_windows_amd64.syso )
    echo "  已生成 $dir/rsrc_windows_amd64.syso"
  elif [ ! -f "$dir/rsrc_windows_amd64.syso" ]; then
    echo "错误：$dir 缺少 rsrc_windows_amd64.syso，且未找到 rsrc 工具。" >&2
    echo "请先执行：go install github.com/akavel/rsrc@latest" >&2
    exit 1
  fi
}

echo "[1/4] 生成 Win32 清单资源…"
gen_syso ../src
gen_syso .

echo "[2/4] 编译主程序（payload）…"
( cd ../src && go build -trimpath -ldflags "-s -w -H=windowsgui" -o /tmp/dsh-remote-payload.exe . )

echo "[3/4] 拷贝 payload…"
mkdir -p payload
cp /tmp/dsh-remote-payload.exe payload/dsh-remote.exe

echo "[4/4] 编译安装器…"
go build -trimpath -ldflags "-s -w -H=windowsgui" -o "$OUT" .

echo "完成：$(cd "$(dirname "$OUT")" && pwd)/$(basename "$OUT") ($(du -h "$OUT" | cut -f1))"
