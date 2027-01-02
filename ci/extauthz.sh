#!/usr/bin/env bash
# make extauthz: run ci/cmd/extauthz with nginx, then fetch the pinned agentgateway release, check its SHA-256, and run it
# with that too (docs/gateway.md, section 10.4). The agentgateway binary stays in coverage/agentgateway-<version> for the next run.
set -euo pipefail

version="${AGENTGATEWAY_VERSION:?}"
sum="${AGENTGATEWAY_SHA256:?}"
go="${GO:-go}"
bin="coverage/agentgateway-${version}"

if ! nginx="$(PATH="$PATH:/usr/sbin" command -v "${NGINX:-nginx}")"; then
	echo "extauthz: no nginx: install it, or set NGINX" >&2
	exit 1
fi
"$go" run ./ci/cmd/extauthz -nginx "$nginx"

if [ ! -x "$bin" ] || ! echo "$sum  $bin" | sha256sum -c --quiet -; then
	mkdir -p coverage
	tmp="$(mktemp coverage/agentgateway.XXXXXX)"
	curl -fsSL --retry 3 -o "$tmp" \
		"https://github.com/agentgateway/agentgateway/releases/download/v${version}/agentgateway-linux-amd64"
	if ! echo "$sum  $tmp" | sha256sum -c --quiet -; then
		rm -f "$tmp"
		echo "extauthz: the agentgateway download does not have the pinned SHA-256" >&2
		exit 1
	fi
	chmod 0755 "$tmp"
	mv "$tmp" "$bin"
fi
"$go" run ./ci/cmd/extauthz -agentgateway "$bin"
