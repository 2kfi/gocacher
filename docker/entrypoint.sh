#!/bin/sh
set -eu

mkdir -p /var/lib/regproxy /var/cache/gocache/pypi /var/cache/pacoloco \
  /var/cache/apt-cacher-ng /var/log/apt-cacher-ng /run/apt-cacher-ng /exports
chown gocache:gocache /var/lib/regproxy /var/cache/gocache /var/cache/pacoloco /exports
chown apt-cacher-ng:apt-cacher-ng /var/cache/apt-cacher-ng /var/log/apt-cacher-ng /run/apt-cacher-ng

exec /usr/bin/supervisord -n -c /etc/supervisor/supervisord.conf
