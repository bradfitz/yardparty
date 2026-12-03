#!/usr/bin/env bash
# Copyright (c) Tailscale Inc & contributors
# SPDX-License-Identifier: BSD-3-Clause

# tunnel.sh forwards local port 3391 to 127.0.0.1:3391 on the Windows test
# host over SSH-over-tailcat.
set -euo pipefail
: "${TC_ADDR:?set TC_ADDR to the tailcat address of the Windows host}"
exec ssh -o ProxyCommand="tailcat $TC_ADDR 22" -o StrictHostKeyChecking=no \
	-o UserKnownHostsFile=/dev/null -o ServerAliveInterval=15 -o LogLevel=ERROR \
	-N -L 3391:127.0.0.1:3391 bradfitz@tsurf </dev/null
