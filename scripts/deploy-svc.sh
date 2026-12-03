#!/usr/bin/env bash
# deploy-svc.sh builds winrdp.exe and redeploys it to the Windows test
# host's winrdp service (installed with -grant-control for the SSH user,
# so no elevation is needed to stop and start it).
#
# Usage: TC_ADDR=<tailcat-addr> [EXP=experiments] scripts/deploy-svc.sh
set -euo pipefail
: "${TC_ADDR:?set TC_ADDR to the tailcat address of the Windows host}"
cd "$(dirname "$0")/.."
GOOS=windows GOARCH=amd64 go build -ldflags "-X main.defaultExp=${EXP:-}" -o /tmp/winrdp-deploy/winrdp.exe ./cmd/winrdp
tailcat ssh "$TC_ADDR" 'sc.exe stop winrdp | Out-Null; for ($i = 0; $i -lt 50 -and (Get-Service winrdp).Status -ne "Stopped"; $i++) { Start-Sleep -Milliseconds 200 }' </dev/null
tailcat cp /tmp/winrdp-deploy/winrdp.exe "$TC_ADDR":winrdp-svc/winrdp.exe
tailcat ssh "$TC_ADDR" 'sc.exe start winrdp | Out-Null; Start-Sleep 3; Get-Service winrdp | Select Status; Get-Content C:\ProgramData\winrdp\service.log -Tail 5; Get-Content C:\ProgramData\winrdp\helper.log -Tail 5 -EA SilentlyContinue' </dev/null
