#!/usr/bin/env bash
# 跑强机侧的纯逻辑断言。
#
# 强机程序依赖 Windows API（walk / user32 / kernel32），在 Linux 上跑不起来，
# 但真正容易写错的那些函数是平台无关的：路径越界判断、zip slip、产物 glob、
# 文件名清洗。这里用 extract.py 从 src/*.go 里**抽取函数原文**（不是复制），
# 拼成一个能在这里编译的小程序，所以测的永远是当前代码。
#
#   ./run.sh
#
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# 审批窗口架构断言：showApproval 必须是"非模态 + channel 交付 + Hide 关闭"。
# 历史上它用 dlg.Run() 的嵌套 modal 循环，关闭时 walk 递归 Dispose 子控件卡住、
# hWnd 归不了零，导致点「允许执行」后窗口不消失、白窗露出、倒计时停住。
# 这里锁住关键标志，防止以后有人改回 modal 循环。
APPROVAL_SRC="$HERE/../src/approval.go"
for pat in 'chan approvalDecision' 'dlg.Show()' 'func hideApproval'; do
  if ! grep -qF "$pat" "$APPROVAL_SRC"; then
    echo "审批架构回潮：approval.go 缺少关键标志 [$pat]" >&2
    exit 1
  fi
done
if awk '/^func showApproval/,/^}/' "$APPROVAL_SRC" | grep -v '^[[:space:]]*//' | grep -q 'dlg\.Run()'; then
  echo "审批架构回潮：showApproval 不应再调用 dlg.Run()（modal 循环）" >&2
  exit 1
fi
echo "审批架构断言 OK（非模态 + channel + Hide）"

python3 "$HERE/extract.py" > "$WORK/extracted.txt"
cat "$HERE/assertions.go.txt" > "$WORK/main.go"
printf '\n' >> "$WORK/main.go"
cat "$WORK/extracted.txt" >> "$WORK/main.go"

cd "$WORK"
printf 'module verify\n\ngo 1.21\n' > go.mod
gofmt -w .
go vet .
go run .
