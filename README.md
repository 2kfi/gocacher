# gocahcer

A single-image, single-port package and container cache gateway. The OCI registry and Arch Linux Pacman cache are implemented natively in Go and run inside the unified gateway process. APT and PyPI integrations remain separate backends.

## What runs inside the image

| Client-facing path | Backend | Role |
| --- | --- | --- |
| \`/v2/\` | Custom Go OCI cache in \`OCI/\` | OCI Distribution API, pull-through cache and authenticated writes |
| \`/pacman/repos/{arch}/{repo}/\` | Native Go cache in \`gateway/internal/pacman/\` | Arch repository metadata, signatures and package archives |
| \`/apt/\` | Debian's \`apt-cacher-ng\` package | Debian/Ubuntu mirror-style cache |
| \`/root/pypi/\` | \`devpi-server\` | PyPI mirror and package index |
| \`/devpi/\` | \`devpi-web\` | devpi browser UI, including \`/+search\` |

Pacman requests are served directly by the Go gateway. There is no Pacoloco process, binary, configuration file, build stage, or Git submodule. The Pacman cache uses only Go's HTTP, filesystem and concurrency packages; its downloads are streamed to disk and atomically committed.

The DevPI integration continues to use its existing Python environment, and APT continues to use Debian's apt-cacher-ng package. Those independent integrations are not part of the native Pacman cache.

All backend daemons bind to loopback inside the container. Only the Go gateway is published, on port 8080.

## Run with Docker Compose

Start the AIO image:

\`\`\`sh
docker compose up -d --build
\`\`\`

The only published port is \`8080\`. Compose creates persistent volumes for the OCI store, devpi data, apt-cacher-ng cache, native Pacman cache, and OCI export output.

To use the prebuilt image:

\`\`\`sh
docker compose pull
docker compose up -d --no-build
\`\`\`

For a reverse-proxy deployment, set the public URLs so devpi generates correct links behind \`/devpi/\`:

\`\`\`sh
GOCACHE_PYPI_OUTSIDE_URL=https://packages.example.test \\
GOCACHE_DEVPI_OUTSIDE_URL=https://packages.example.test/devpi \\
docker compose up -d
\`\`\`

If you publish directly on a non-default port, also update these URLs to match the externally visible address. Put TLS termination in front of the one HTTP gateway port; do not publish internal daemon ports.

## Pacman mirror configuration

The gateway keeps the existing public URLs:

\`\`\`text
/pacman/repos/{arch}/{repo}/
\`\`\`

The default architecture/repository matrix is:

| Architecture | Repositories |
| --- | --- |
| \`x86_64\` | \`core\`, \`extra\`, \`multilib\` |
| \`aarch64\` | \`core\`, \`extra\` |

There is deliberately no \`aarch64/multilib\` route.

The deployed configuration is in \`gateway/docker/gocache.yaml\`. Each architecture defines an ordered list of mirror roots and a repository path below each root. The defaults migrate the existing mirror configuration:

\`\`\`yaml
pacman:
  cache_dir: /var/cache/gocache/pacman
  max_cache_size: 107374182400 # bytes; 100 GiB
  metadata_ttl: 5m
  package_ttl: 720h
  gc_interval: 30m
  request_timeout: 1h
  dial_timeout: 10s
  response_header_timeout: 30s
  retries: 2
  architectures:
    x86_64:
      mirrors:
        - https://geo.mirror.pkgbuild.com
        - https://mirrors.kernel.org/archlinux
      paths:
        core: core/os/x86_64
        extra: extra/os/x86_64
        multilib: multilib/os/x86_64
    aarch64:
      mirrors:
        - https://mirror.archlinuxarm.org
      paths:
        core: core/os/aarch64
        extra: extra/os/aarch64
  repositories:
    core:
      architectures: [x86_64, aarch64]
    extra:
      architectures: [x86_64, aarch64]
    multilib:
      architectures: [x86_64]
\`\`\`

Mirror list order is authoritative. On a network error, 404, 429 or 5xx response, the cache retries the current mirror according to \`retries\`, then moves to the next configured mirror. Redirects are followed only when their destination origin is also explicitly configured for an architecture.

## Pacman client configuration

Use the same URL shape as before. An example \`/etc/pacman.d/gocache-mirrorlist\`:

\`\`\`ini
Server = https://packages.example.test/pacman/repos/$arch/$repo/
\`\`\`

Then include it near the top of \`/etc/pacman.conf\`:

\`\`\`ini
[core]
Include = /etc/pacman.d/gocache-mirrorlist

[extra]
Include = /etc/pacman.d/gocache-mirrorlist

[multilib]
Include = /etc/pacman.d/gocache-mirrorlist
\`\`\`

For an ARM client, use the same include for \`core\` and \`extra\`; \`multilib\` is not configured for \`aarch64\`.

## Pacman cache behavior

- Repository databases and file lists (\`.db\`, \`.files\`, compressed variants) use the short \`metadata_ttl\`. Once stale, they are conditionally revalidated with upstream ETag and Last-Modified validators.
- Metadata signatures are kept as distinct, byte-for-byte objects and follow the metadata TTL.
- Versioned package archives and their detached signatures use the longer \`package_ttl\`. Old package versions are valid cache keys and are not rewritten or pruned based on current repository metadata.
- Package objects may be served stale when every mirror is unavailable or returns a transient error / not-found response. Repository metadata is not served indefinitely stale.
- Full downloads stream into a temporary file, validate the completed byte count and SHA-256 digest, fsync, and atomically rename into the cache. Interrupted downloads are discarded.
- Concurrent requests for the same artifact share a single in-flight download. A partial Range response is never promoted to a complete cache object. Range and HEAD requests work from a cached file; Range misses pass through without caching partial bytes.
- Cache hits and misses are indicated by the \`X-Gocache-Cache\` response header. The cache also emits the selected mirror in \`X-Gocache-Upstream\`.
- Background garbage collection removes expired entries and enforces \`max_cache_size\`, skipping objects with active downloads.

The cache directory is configurable with \`pacman.cache_dir\`; Docker Compose persists it at \`/var/cache/gocache/pacman\` using the \`pacman-cache\` volume. \`max_cache_size\` is measured in bytes. TTL and timeout values use Go duration syntax (for example \`5m\`, \`720h\`, or \`30s\`).

## Migration from Pacoloco

1. Pull the updated image and recreate the container.
2. Keep existing pacman.conf mirror URLs unchanged; the public \`/pacman/repos/$arch/$repo/\` route is preserved.
3. Remove any separately managed Pacoloco container or service. The gateway now resolves configured mirror roots and caches files itself.
4. The old \`/var/cache/pacoloco\` data is not imported. The native cache starts in \`/var/cache/gocache/pacman\`; the old Pacoloco volume can be removed after verifying the new cache is working.

## Other package clients

APT mirror-style source:

\`\`\`text
deb http://packages.example.test/apt/deb.debian.org/debian stable main
\`\`\`

pip index:

\`\`\`sh
python -m pip config set global.index-url https://packages.example.test/root/pypi/+simple/
\`\`\`

devpi search UI:

\`\`\`text
https://packages.example.test/devpi/+search
\`\`\`

For OCI clients, use the gateway as a registry mirror for Docker Hub, or use upstream prefixes for other registries, as documented in [OCI/README.md](OCI/README.md). TLS is strongly recommended for any network-facing registry.

## Upstream code stays upstream

The repository does not vendor devpi. It remains a Git submodule pinned to an upstream commit:

- \`deps/devpi\` → [devpi/devpi](https://github.com/devpi/devpi), which contains both \`server/\` and the \`web/\` search plugin.

Dependabot checks the submodule reference weekly and opens update PRs. To update manually:

\`\`\`sh
git submodule update --remote --merge
git add .gitmodules deps/devpi
git commit -m "Update devpi backend submodule"
\`\`\`

apt-cacher-ng is installed from Debian's package repository rather than copied into this repository. Debian publishes the package from its [Salsa source repository](https://salsa.debian.org/blade/apt-cacher-ng).

## OCI note

The in-tree Go implementation under \`OCI/\` is the HTTP OCI registry/cache used by \`/v2/\`. The separately supplied \`OCI_puller.py\` is a command-line exporter: it downloads an image from a registry and writes a Docker-loadable \`.tar.gz\` archive for later \`docker load\`. It is not a network registry daemon and is not started as a background service in the AIO container.

## Build and publish

Build locally:

\`\`\`sh
git clone --recurse-submodules https://github.com/2kfi/gocahcer.git
cd gocahcer
docker compose build
\`\`\`

CI tests and vets the OCI implementation and gateway, runs the Go gateway build with \`CGO_ENABLED=0\`, and builds the final image. The CD workflow publishes multi-architecture images to \`ghcr.io/2kfi/gocahcer\` on pushes to \`main\`, AIO feature branches, and version tags. It also performs a weekly image rebuild. The remaining devpi submodule pointer is handled separately by Dependabot.

Image tags include \`latest\` on \`main\`, the branch or version tag, and a commit-SHA tag.
