#!/usr/bin/env bash
# 开发期直接启动强机程序（不构建安装器）。
# 需要 Windows 环境；-headless 表示不开托盘、只起 HTTP 服务并输出日志。
set -euo pipefail
cd "$(dirname "$0")/strong-side/src"

if [ ! -f rsrc_windows_amd64.syso ]; then
  echo "生成 Win32 清单资源…"
  export PATH="$PATH:$(go env GOPATH)/bin"
  command -v rsrc >/dev/null 2>&1 || go install github.com/akavel/rsrc@latest
  rsrc -manifest app.manifest -o rsrc_windows_amd64.syso
fi

echo "启动 dsh-remote（headless）。Ctrl+C 结束。"
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go run . -headless
