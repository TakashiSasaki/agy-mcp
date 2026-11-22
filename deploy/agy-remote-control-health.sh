#!/bin/sh
set -eu

unit=antigravity-cli-daemon.service
agy=${AGY_MCP_AGY_PATH:-agy}

if systemctl --user is-active --quiet "$unit" &&
    status=$(timeout 10s "$agy" remote-control status 2>&1) &&
    printf '%s\n' "$status" | grep -Fxq 'Daemon status: active'; then
    printf '%s\n' "$unit is active"
else
    printf '%s\n' "$unit is unhealthy and requires operator attention" >&2
    exit 1
fi
