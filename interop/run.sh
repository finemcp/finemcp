#!/usr/bin/env bash
# Runs the official MCP SDK clients (TypeScript and Python) against a finemcp
# server. Needs node/npm and uv. Usage: interop/run.sh
set -euo pipefail

cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'kill "${srv:-}" "${pysrv:-}" 2>/dev/null || true; rm -rf "$work"' EXIT

go build -o "$work/server" ./interop/server
"$work/server" >"$work/url" 2>"$work/err" &
srv=$!
for _ in $(seq 50); do [ -s "$work/url" ] && break; sleep 0.1; done
url=$(head -1 "$work/url")
echo "finemcp interop server at $url"

echo "== Python SDK (mcp>=2.3)"
uvx --from 'mcp>=2.3,<3' python interop/py_client.py "$url"

echo "== TypeScript SDK (@modelcontextprotocol/client ^2.4)"
cp interop/ts_client.mjs "$work/"
(cd "$work" && npm init -y >/dev/null && npm i --silent '@modelcontextprotocol/client@^2.4')
for mode in pin auto legacy legacy; do
  (cd "$work" && node ts_client.mjs "$url" "$mode")
done
echo "== finemcp client -> Python SDK server"
port=$((20000 + RANDOM % 10000))
uvx --from 'mcp>=2.3,<3' python interop/py_server.py "$port" >"$work/pysrv.log" 2>&1 &
pysrv=$!
for _ in $(seq 100); do curl -s -o /dev/null "http://127.0.0.1:$port/" && break; sleep 0.2; done
go run ./interop/client "http://127.0.0.1:$port/mcp"
echo "interop: all OK"
