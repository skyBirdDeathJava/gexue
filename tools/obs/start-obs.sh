#!/bin/bash
# 启动 Loki + Alloy 日志管道（无 Docker，原生二进制）。
# 前提：本目录下有 loki-darwin-arm64 / alloy-darwin-arm64（下载解压自 GitHub release）。
cd "$(dirname "$0")"

if [ ! -x ./loki-darwin-arm64 ] || [ ! -x ./alloy-darwin-arm64 ]; then
  echo "缺少二进制：先下载 loki-darwin-arm64 和 alloy-darwin-arm64 到本目录"
  exit 1
fi

echo "启动 Loki（:3100）..."
./loki-darwin-arm64 -config.file=loki-config.yaml > loki.log 2>&1 &
echo $! > loki.pid

sleep 3

echo "启动 Alloy（采集 logs/gexue_*.log → 推 Loki）..."
./alloy-darwin-arm64 run alloy-config.alloy > alloy.log 2>&1 &
echo $! > alloy.pid

echo "已启动。停止：kill \$(cat loki.pid alloy.pid)"
