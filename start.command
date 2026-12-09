#!/bin/bash
# FileBridge 一键启动：双击本文件即可
cd "$(dirname "$0")" || exit 1
export PYTHONPATH="$PWD/.pylib"
PORT="${FILEBRIDGE_PORT:-8899}"

# 启动后自动在浏览器打开本机页面（不想自动打开就注释掉这行）
( sleep 1.2; open "http://127.0.0.1:${PORT}" ) &

exec python3 server.py "$@"
