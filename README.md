# gocahcer

A single-image, single-port package and container cache gateway. It fronts the existing Go OCI registry and runs the package-cache daemons beside it in one container.

## What runs inside the image

| Client-facing path | Backend | Role |
| --- | --- | --- |
| `/v2/` | Custom Go OCI cache in `OCI/` | OCI Distribution API, pull-through cache and authenticated writes |
| `/pacman/repos/{arch}/{repo}/` | [Pacoloco](https://github.com/anatol/pacoloco) | Lazy Arch Linux package mirror |
| `/apt/` | Debian's `apt-cacher-ng` package | Debian/Ubuntu mirror-style cache |
| `/root/pypi/` | [devpi-server](https://github.com/devpi/devpi) | PyPI mirror and package index |
| `/devpi/` | [devpi-web](https://github.com/devpi/devpi/tree/main/web) | devpi browser UI, including `/+search` |

All daemons bind to loopback inside the container. Only the Go gateway is published, on port 8080. Metrics remain private as well.

The container healthcheck concurrently verifies the gateway, apt-cacher-ng, devpi-server, devpi-web search route, the default PyPI mirror index, and Pacoloco metrics. A missing or unresponsive package backend therefore makes the container unhealthy instead of reporting a false-positive healthy state.

## Run with Docker Compose

Start the AIO image:

```sh
docker compose up -d --build
```

The only published port is `8080`. Compose creates persistent volumes for the OCI store, devpi data, apt-cacher-ng cache, Pacoloco cache, and OCI export output.

To use the prebuilt image:

```sh
docker compose pull
docker compose up -d --no-build
```

For a reverse-proxy deployment, set the public URLs so devpi generates correct links behind `/devpi/`:

```sh
GOCACHE_PYPI_OUTSIDE_URL=https://packages.example.test \
GOCACHE_DEVPI_OUTSIDE_URL=https://packages.example.test/devpi \
docker compose up -d
```

If you publish directly on a non-default port, also update these URLs to match the externally visible address. Put TLS termination in front of the one HTTP gateway port; do not publish any internal daemon ports.

## Client configuration

APT mirror-style source:

```text
deb http://packages.example.test/apt/deb.debian.org/debian stable main
```

pip index:

```sh
python -m pip config set global.index-url https://packages.example.test/root/pypi/+simple/
```

devpi search UI:

```text
https://packages.example.test/devpi/+search
```

Pacman mirror:

```ini
Server = https://packages.example.test/pacman/repos/$arch/$repo/
```

For OCI clients, use the gateway as a registry mirror for Docker Hub, or use upstream prefixes for other registries, as documented in [OCI/README.md](OCI/README.md). TLS is strongly recommended for any network-facing registry.

## Upstream code stays upstream

The repository does not vendor Pacoloco or devpi. They are Git submodules pinned to upstream commits:

- `deps/pacoloco` → [anatol/pacoloco](https://github.com/anatol/pacoloco)
- `deps/devpi` → [devpi/devpi](https://github.com/devpi/devpi), which contains both `server/` and the `web/` search plugin.

Dependabot checks the submodule references weekly and opens update PRs. To update manually:

```sh
git submodule update --remote --merge
git add .gitmodules deps/devpi deps/pacoloco
git commit -m "Update cache backend submodules"
```

apt-cacher-ng is installed from Debian's package repository rather than copied into this repository. Debian publishes the package from its [Salsa source repository](https://salsa.debian.org/blade/apt-cacher-ng); the AIO build installs the maintained distribution package.

## OCI note

The in-tree Go implementation under `OCI/` is the HTTP OCI registry/cache used by `/v2/`. The separately supplied `OCI_puller.py` is a command-line exporter: it downloads an image from a registry and writes a Docker-loadable `.tar.gz` archive for later `docker load`. It is not an OCI registry daemon and does not replace the `/v2/` service, so it is not started as a background service in the AIO container.

## Build and publish

Build locally:

```sh
git clone --recurse-submodules https://github.com/2kfi/gocahcer.git
cd gocahcer
docker compose build
```

The CI workflow checks the Go gateway, custom OCI implementation and linked Pacoloco source, then builds the final image. The CD workflow publishes multi-architecture images to `ghcr.io/2kfi/gocahcer` on pushes to `main`, AIO feature branches, and version tags. It also performs a weekly image rebuild. Submodule pointer updates are handled separately by Dependabot.

Image tags include `latest` on `main`, the branch or version tag, and a commit-SHA tag.
