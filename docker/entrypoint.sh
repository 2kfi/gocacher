#!/bin/sh
set -eu

mkdir -p /var/lib/regproxy /var/cache/gocache/pypi /var/cache/gocache/apt \
  /var/cache/pacoloco /exports
chown -R gocache:gocache /var/lib/regproxy /var/cache/gocache /var/cache/pacoloco /exports
# Bind mounts and reused volumes may retain root ownership independently.
chown -R gocache:gocache /var/cache/gocache/apt

exec /usr/bin/supervisord -n -c /etc/supervisor/supervisord.conf
