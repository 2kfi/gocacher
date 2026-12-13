#!/bin/sh
set -eu

check() {
  name=$1
  url=$2
  if ! wget -q -T 3 -O /dev/null "$url"; then
    echo "unhealthy: $name is not responding" >&2
    exit 1
  fi
}

check gateway "http://127.0.0.1:8080/v2/"
check apt-cacher-ng "http://127.0.0.1:3142/acng-report.html"
check devpi-server "http://127.0.0.1:3141/+status"
check devpi-web-search "http://127.0.0.1:3141/+search"
check pypi-mirror "http://127.0.0.1:3141/root/pypi/+simple/"

echo "healthy: gateway and enabled cache backends are responding"
