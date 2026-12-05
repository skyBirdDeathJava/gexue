#!/bin/bash
# 停止后台组件：Loki / Alloy / Grafana（gexue 是前台，Ctrl+C 即可）
cd "$(dirname "$0")"

[ -f tools/obs/loki.pid ]   && kill "$(cat tools/obs/loki.pid)"   && echo "Loki 已停止"
[ -f tools/obs/alloy.pid ]  && kill "$(cat tools/obs/alloy.pid)"  && echo "Alloy 已停止"
[ -f tools/grafana-13.2.0/data/grafana.pid ] && kill "$(cat tools/grafana-13.2.0/data/grafana.pid)" && echo "Grafana 已停止"
echo "（postgres 如需停：/opt/homebrew/opt/postgresql@18/bin/pg_ctl -D /opt/homebrew/var/postgresql@18 stop）"
