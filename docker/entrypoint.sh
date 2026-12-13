#!/bin/sh
set -eu

mkdir -p /var/lib/regproxy /var/lib/devpi /var/cache/gocache/pacman \
  /var/cache/apt-cacher-ng /var/log/apt-cacher-ng /run/apt-cacher-ng /exports
chown gocache:gocache /var/lib/regproxy /var/cache/gocache/pacman /exports
chown devpi:devpi /var/lib/devpi
chown apt-cacher-ng:apt-cacher-ng /var/cache/apt-cacher-ng /var/log/apt-cacher-ng /run/apt-cacher-ng

# Initialize devpi's persistent server directory exactly once. The data volume
# is retained across container updates, so initialization is not repeated.
if [ ! -f /var/lib/devpi/.gocache-initialized ]; then
  su -s /bin/sh devpi -c "/opt/devpi/bin/devpi-init --serverdir /var/lib/devpi"
  touch /var/lib/devpi/.gocache-initialized
  chown devpi:devpi /var/lib/devpi/.gocache-initialized
fi

exec /usr/bin/supervisord -n -c /etc/supervisor/supervisord.conf
