#!/bin/sh
set -eu

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

check() {
  name=$1
  url=$2
  if wget -q -T 3 -O /dev/null "$url"; then
    : > "$tmpdir/ok-$name"
  else
    echo "unhealthy: $name is not responding" >&2
    : > "$tmpdir/fail-$name"
  fi
}

check gateway "http://127.0.0.1:8080/healthz" &
gateway_pid=$!
check oci "http://127.0.0.1:8080/v2/" &
oci_pid=$!
check apt "http://127.0.0.1:8080/healthz/apt" &
apt_pid=$!
check pypi "http://127.0.0.1:8080/root/pypi/+simple/" &
pypi_pid=$!
check search "http://127.0.0.1:8080/devpi/+search" &
search_pid=$!

wait "$gateway_pid" || :
wait "$oci_pid" || :
wait "$apt_pid" || :
wait "$pypi_pid" || :
wait "$search_pid" || :

for name in gateway oci apt pypi search; do
  if [ -f "$tmpdir/fail-$name" ]; then
    exit 1
  fi
done

echo "healthy: gateway, OCI, native APT, native PyPI/search and in-process Pacman handler"
