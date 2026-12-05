#!/bin/bash
# 一键启动完整栈：postgres → Loki/Alloy（日志管道）→ Grafana → gexue
# 用法：./start-all.sh   （gexue 前台运行，Ctrl+C 停止；其余后台常驻）
set -e
cd "$(dirname "$0")"

PG_BIN=/opt/homebrew/opt/postgresql@18/bin
PG_DATA=/opt/homebrew/var/postgresql@18

echo "== ① postgres =="
if $PG_BIN/pg_isready -h localhost -p 5432 -q >/dev/null 2>&1; then
  echo "  postgres 已在运行"
else
  echo "  启动 postgres（需 LC_ALL=en_US.UTF-8，macOS locale bug）..."
  export LC_ALL=en_US.UTF-8
  $PG_BIN/pg_ctl -D "$PG_DATA" -l "$PG_DATA/server.log" start
  sleep 2
fi

echo "== ② Loki + Alloy（日志管道）=="
if pgrep -f "loki-darwin-arm64" >/dev/null 2>&1; then
  echo "  Loki 已在运行"
else
  ./tools/obs/start-obs.sh
fi

echo "== ③ Grafana =="
if pgrep -f "bin/grafana" >/dev/null 2>&1; then
  echo "  Grafana 已在运行"
else
  ./tools/grafana-13.2.0/start-grafana.sh
fi

echo "== ④ gexue（前台，Ctrl+C 停止）=="
set -a; source .env; set +a
go run cmd/gexue/main.go
