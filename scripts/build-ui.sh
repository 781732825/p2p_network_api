#!/usr/bin/env bash
# 构建管理台前端。
#
# 产物落到 pkg/server/web/dist/ 并**提交进仓库**：这样 `go build` 不需要 Node，
# CI 的交叉编译矩阵与离线打包都不会被前端卡住。
#
# 一致性由 CI 保证：本脚本执行后若 `git diff --exit-code pkg/server/web/dist`
# 失败，说明有人改了源码却没重新构建。
set -euo pipefail

cd "$(dirname "$0")/.."

if ! command -v npm >/dev/null 2>&1; then
  echo "错误：未找到 npm。前端构建需要 Node.js（CI 中有；本地可用 Docker）。" >&2
  echo "  提示：只改后端时无需运行本脚本，dist/ 已提交在仓库中。" >&2
  exit 1
fi

cd web
if [ ! -d node_modules ]; then
  echo "==> 安装依赖"
  npm ci
fi
echo "==> 类型检查 + 构建"
npm run build

cd ..
echo "==> 产物："
ls -la pkg/server/web/dist/ | head -5
echo "完成。请把 pkg/server/web/dist 的变更一并提交。"
