#!/bin/sh
set -eu

# Verify the public gateway, native APT/PyPI routes, and the Pacoloco daemon.
# Run checks concurrently to fit Docker's healthcheck timeout.
checks="
gateway|http://127.0.0.1:8080/healthz
native-apt|http://127.0.0.1:8080/healthz/apt
pypi-index|http://127.0.0.1:8080/root/pypi/+simple/
pypi-search|http://127.0.0.1:8080/devpi/+search
pacoloco|http://127.0.0.1:9129/metrics
"
pids=""
for check in $checks; do
  name=${check%%|*}
  url=${check#*|}
  (
    wget -q --tries=1 --timeout=3 -O /dev/null "$url" ||
      { echo "unhealthy: $name" >&2; exit 1; }
  ) &
  pids="$pids $!"
done
failed=0
for pid in $pids; do
  wait "$pid" || failed=1
done
[ "$failed" -eq 0 ] || exit 1
echo "healthy: gateway and all cache services are responding"
