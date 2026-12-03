#!/usr/bin/env bash
# Copyright (c) Tailscale Inc & contributors
# SPDX-License-Identifier: BSD-3-Clause

# deploy-svc.sh builds yardparty.exe and redeploys it to the Windows test
# host's yardparty service (installed with -grant-control for the SSH user,
# so no elevation is needed to stop and start it).
#
# Usage: TC_ADDR=<tailcat-addr> [EXP=experiments] scripts/deploy-svc.sh
set -euo pipefail
: "${TC_ADDR:?set TC_ADDR to the tailcat address of the Windows host}"
cd "$(dirname "$0")/.."
GOOS=windows GOARCH=amd64 go build -ldflags "-X main.defaultExp=${EXP:-}" -o /tmp/yardparty-deploy/yardparty.exe ./cmd/yardparty
tailcat ssh "$TC_ADDR" 'sc.exe stop yardparty | Out-Null; for ($i = 0; $i -lt 50 -and (Get-Service yardparty).Status -ne "Stopped"; $i++) { Start-Sleep -Milliseconds 200 }' </dev/null
tailcat cp /tmp/yardparty-deploy/yardparty.exe "$TC_ADDR":yardparty-svc/yardparty.exe
tailcat ssh "$TC_ADDR" 'sc.exe start yardparty | Out-Null; Start-Sleep 3; Get-Service yardparty | Select Status; Get-Content C:\ProgramData\yardparty\service.log -Tail 5; Get-Content C:\ProgramData\yardparty\helper.log -Tail 5 -EA SilentlyContinue' </dev/null
