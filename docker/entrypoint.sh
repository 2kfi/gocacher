#!/bin/sh
set -eu

mkdir -p /var/lib/regproxy /var/cache/gocache/pypi /var/cache/gocache/apt \
  /var/cache/gocache/pacman /exports
chown -R gocache:gocache /var/lib/regproxy /var/cache/gocache /exports

exec /usr/bin/supervisord -n -c /etc/supervisor/supervisord.conf
