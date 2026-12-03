#!/usr/bin/env bash
# Copyright (c) Tailscale Inc & contributors
# SPDX-License-Identifier: BSD-3-Clause

# deploy.sh builds yardparty.exe, copies it to the Windows test host over
# tailcat, and (re)starts it with the given arguments.
#
# Usage: TC_ADDR=<tailcat-addr> scripts/deploy.sh [yardparty args...]
set -euo pipefail
: "${TC_ADDR:?set TC_ADDR to the tailcat address of the Windows host}"
cd "$(dirname "$0")/.."
GOOS=windows GOARCH=amd64 go build -o /tmp/yardparty-deploy/yardparty.exe ./cmd/yardparty
tailcat ssh "$TC_ADDR" 'Stop-Process -Name yardparty -Force -EA SilentlyContinue; Start-Sleep -Milliseconds 500' </dev/null
tailcat cp /tmp/yardparty-deploy/yardparty.exe "$TC_ADDR":
args=""
for a in "$@"; do args="$args,\"$a\""; done
args="\"-logfile\",\"C:\\Users\\bradfitz\\yardparty.log\"$args"
tailcat ssh "$TC_ADDR" "Remove-Item C:\\Users\\bradfitz\\yardparty.log -EA SilentlyContinue; Start-Process -FilePath C:\\Users\\bradfitz\\yardparty.exe -ArgumentList $args -WindowStyle Hidden; Start-Sleep 1; Get-Process yardparty | select Id,SessionId; Get-Content C:\\Users\\bradfitz\\yardparty.log" </dev/null
