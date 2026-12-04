#!/usr/bin/env bash
# Usage: packaging/test/mcp-smoke.sh <program> [args...]
# Runs `<program> [args...] mcp`, the way AI clients start LowQuery, and checks
# that it answers MCP initialize and tools/list over stdio. It needs no window
# or display: main.go serves MCP before Wails starts.
set -euo pipefail

out="$(mktemp)"
trap 'rm -f "$out"' EXIT
requests='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ci","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}'

if command -v timeout >/dev/null 2>&1; then
	limit=(timeout 60)
else
	limit=(perl -e 'alarm shift; exec @ARGV' 60)
fi
printf '%s\n' "$requests" | "${limit[@]}" "$@" mcp > "$out"
cat "$out"
grep -q '"serverInfo"' "$out"
grep -q '"list_connections"' "$out"
echo "MCP answered: $*"
