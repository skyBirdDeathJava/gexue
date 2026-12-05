#!/bin/bash
# 启动 Grafana（provisioning 自动注册 Prometheus + Loki 数据源 + 检索面板）。
# 访问：http://localhost:3000
cd "$(dirname "$0")"
./bin/grafana server --config conf/custom.ini > data/grafana.log 2>&1 &
echo $! > data/grafana.pid
echo "Grafana 启动（:3000）。停止：kill \$(cat data/grafana.pid)"
