#!/usr/bin/env bash
# deploy.sh builds winrdp.exe, copies it to the Windows test host over
# tailcat, and (re)starts it with the given arguments.
#
# Usage: TC_ADDR=<tailcat-addr> scripts/deploy.sh [winrdp args...]
set -euo pipefail
: "${TC_ADDR:?set TC_ADDR to the tailcat address of the Windows host}"
cd "$(dirname "$0")/.."
GOOS=windows GOARCH=amd64 go build -o /tmp/winrdp-deploy/winrdp.exe ./cmd/winrdp
tailcat ssh "$TC_ADDR" 'Stop-Process -Name winrdp -Force -EA SilentlyContinue; Start-Sleep -Milliseconds 500' </dev/null
tailcat cp /tmp/winrdp-deploy/winrdp.exe "$TC_ADDR":
args=""
for a in "$@"; do args="$args,\"$a\""; done
args="\"-logfile\",\"C:\\Users\\bradfitz\\winrdp.log\"$args"
tailcat ssh "$TC_ADDR" "Remove-Item C:\\Users\\bradfitz\\winrdp.log -EA SilentlyContinue; Start-Process -FilePath C:\\Users\\bradfitz\\winrdp.exe -ArgumentList $args -WindowStyle Hidden; Start-Sleep 1; Get-Process winrdp | select Id,SessionId; Get-Content C:\\Users\\bradfitz\\winrdp.log" </dev/null
