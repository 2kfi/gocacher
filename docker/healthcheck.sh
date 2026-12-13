#!/bin/sh
set -eu

# Verify the public gateway, OCI registry route, native APT/PyPI routes, and
# Pacoloco daemon. Run checks concurrently to fit Docker's healthcheck timeout.
check() {
  name=$1
  url=$2
  if wget -q --tries=1 --timeout=3 -O /dev/null "$url"; then
    return 0
  fi

  # A registry configured for authentication may correctly answer 401 on the
  # unauthenticated /v2/ probe. That still confirms the OCI route is alive.
  if [ "$name" = "oci-registry" ]; then
    response="$(wget --server-response --spider --tries=1 --timeout=3 "$url" 2>&1 || true)"
    if printf '%s\n' "$response" | grep -Eq 'HTTP/[0-9.]+ 401([[:space:]]|$)'; then
      return 0
    fi
  fi

  echo "unhealthy: $name" >&2
  return 1
}

checks="
gateway|http://127.0.0.1:8080/healthz
oci-registry|http://127.0.0.1:8080/v2/
native-apt|http://127.0.0.1:8080/healthz/apt
pypi-index|http://127.0.0.1:8080/root/pypi/+simple/
pypi-search|http://127.0.0.1:8080/devpi/+search
pacoloco|http://127.0.0.1:9129/metrics
"

pids=""
for check_line in $checks; do
  name=${check_line%%|*}
  url=${check_line#*|}
  (check "$name" "$url") &
  pids="$pids $!"
done

failed=0
for pid in $pids; do
  wait "$pid" || failed=1
done
[ "$failed" -eq 0 ] || exit 1

echo "healthy: gateway and all cache services are responding"
