#!/usr/bin/env bash
# Copyright (c) Tailscale Inc & contributors
# SPDX-License-Identifier: BSD-3-Clause

# mstsc-test.sh launches mstsc on the Windows test host against the
# loopback dev listener and prints the server log and the RDP client's
# event log entries for the attempt.
set -euo pipefail
: "${TC_ADDR:?set TC_ADDR to the tailcat address of the Windows host}"
wait=${WAIT:-8}
port=${PORT:-3391}
tailcat ssh "$TC_ADDR" "Stop-Process -Name mstsc -EA SilentlyContinue; \$t=(Get-Date).AddSeconds(-1); \$n=(Get-Content C:\\Users\\bradfitz\\yardparty.log).Count; Start-Process mstsc -ArgumentList '/v:127.0.0.1:$port','/w:1280','/h:800'; Start-Sleep $wait; Get-Content C:\\Users\\bradfitz\\yardparty.log | Select -Skip \$n | Select-String -NotMatch 'channel join'; Get-WinEvent -LogName Microsoft-Windows-TerminalServices-RDPClient/Operational -MaxEvents 30 | ? TimeCreated -gt \$t | sort TimeCreated | % { \$_.TimeCreated.ToString('HH:mm:ss') + ' ' + \$_.Id + ' ' + \$_.Message }" </dev/null
