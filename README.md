<h1 align="center">
  <img src="branding/gocacher-logo-light.svg" alt="gocacher - package cache gateway" width="560" />
</h1>

**gocacher** is a self-hosted cache gateway for OCI images and APT, Pacman, and PyPI packages. It brings these services together behind one Go gateway, one Docker image, and one public HTTP port.

Use it to put a cache close to your machines and build infrastructure without deploying a separate public service for every package ecosystem.

## Why gocacher?

- **One entry point:** OCI, APT, Pacman, and PyPI use the same gateway.
- **Native Go cache services:** APT, PyPI, and Pacman are implemented in Go; the OCI cache is included in the repository.
- **Self-hosted:** cache data is stored in persistent volumes you control.
- **Useful operator tools:** export/import selected cache data and prefetch supported packages, dependencies, and image layers.
- **Existing clients:** configure your package managers and container tools to use the gateway's documented routes.

## Get started

Requirements: Docker Engine with the Docker Compose plugin.

```sh
git clone https://github.com/2kfi/gocacher.git
cd gocacher
cp .env.example .env
```

Edit `.env` for this host. The example file uses port `8080`; for a reverse-proxy deployment, set `GOCACHE_PYPI_OUTSIDE_URL` to the externally reachable HTTPS origin.

Start the gateway:

```sh
docker compose up -d --build
```

To use the published image instead of building locally:

```sh
docker compose pull
docker compose up -d --no-build
```

The gateway listens on the host port configured by `GOCACHE_PORT` (default `8080`). Put TLS at your reverse proxy and forward traffic to the gateway. Do not publish internal service ports.

## Supported services

The route table below is the quickest way to see what the gateway exposes. The following sections explain each service and its configuration.

## Documentation map

- [Service routes](#services)
- [Deployment and environment configuration](#deployment-details)
- [pip/PyPI client setup](#pip-configuration)
- [PyPI search and indexing](#package-search-and-indexing)
- [Pacman configuration](#pacman-cache-configuration)
- [APT configuration](#apt-mirror-configuration)
- [Cache export and import](#exporting-and-importing-cache-archives)
- [Prefetch API](#package-and-dependency-prefetch-api)
- [Branding guide](AGENTS-BRANDING.md) · [Logo SVG assets](branding/)

---

## Services

| Public path | Backend | Role |
| --- | --- | --- |
| `/v2/` | In-tree Go OCI cache in `OCI/` | OCI Distribution API, pull-through cache and authenticated writes |
| `/root/pypi/` | Native Go PyPI service in `gateway/internal/pypi/` | PEP 503/691 Simple API, artifact cache and project JSON |
| `/devpi/+search` | Native Go search index | Local PyPI name and indexed-metadata search UI |
| `/devpi/+search.json` | Native Go search index | Programmatic JSON search |
| `/pacman/repos/{arch}/{repo}/` | Native Go cache in `gateway/internal/pacman/` | Lazy Arch Linux repository mirror with disk-backed package and metadata caching |
| `/apt/{mirror-host}/{repository-path}` | Native Go APT cache in `gateway/internal/aptcache` | Debian/Ubuntu disk-backed pull-through cache |
| `/gamecdn/{host}/{path}` and configured game CDN Host headers | Native Go game CDN cache in `gateway/internal/gamecdn` | Optional LanCache-inspired pull-through cache for allowlisted game download domains |
| `POST /api/v1/cache/prefetch` | Authenticated cache resolver | Resolves and prefetches packages, dependencies, and OCI image layers across all cache backends |

Only the gateway is published on port 8080. Internal daemon ports and metrics remain private.

## Deployment details

Create a host-specific environment file, then start the AIO image:

```sh
cp .env.example .env
# Edit .env: set GOCACHE_PORT, TZ, and the public PyPI origin.
docker compose up -d --build
```

The Compose file reads these values from `.env`. In particular, `GOCACHE_PYPI_OUTSIDE_URL` is passed through to the container rather than being replaced with a localhost default. For a reverse-proxy deployment, set it to the externally reachable HTTPS origin, for example:

```dotenv
GOCACHE_PORT=8080
TZ=Asia/Amman
GOCACHE_PYPI_OUTSIDE_URL=https://packages.example.test
```

Persistent volumes are created for the OCI store, PyPI cache and search index, native APT object cache, native Pacman object cache, game CDN object cache, and OCI export output.

To use the prebuilt image:

```sh
docker compose pull
docker compose up -d --no-build
```

The default public origin is `http://localhost:<GOCACHE_PORT>`. `GOCACHE_DEVPI_OUTSIDE_URL` remains accepted for legacy configuration compatibility; it is no longer used to contact devpi, and the native search UI is served at the local `/devpi/` route.

Terminate TLS at the reverse proxy and forward requests to the gateway's single HTTP port. Do not publish internal service ports.

## pip configuration

The Simple API endpoint remains compatible with the existing pip configuration:

```sh
python -m pip config set global.index-url \
  https://packages.example.test/root/pypi/+simple/
```

The server supports PEP 503 HTML and PEP 691 JSON responses, project-name normalization, `Requires-Python`, yanked releases, SHA256 hashes, PEP 658 core metadata links, wheel and source archive downloads, conditional requests, and byte ranges for cached artifacts. Distribution links are rewritten to opaque `/root/pypi/files/...` gateway URLs; clients do not receive direct `files.pythonhosted.org` download URLs.

The mirror is a public pull-through cache. It does not implement private hosted indexes, user permissions, package uploads, devpi stages, or the devpi plugin ecosystem.

## Package search and indexing

Open:

```text
https://packages.example.test/devpi/+search
```

The HTML interface works without JavaScript. Search by project name at any point after the upstream project list has been indexed. The JSON endpoint is:

```text
GET /devpi/+search.json?q=django&page=1&per_page=20
```

The indexer uses the upstream PyPI Simple project listing to discover names. It then fetches project JSON metadata in bounded batches and persists the local search index. Metadata indexing is incremental: each refresh processes at most `metadata_per_refresh` projects. A project name may therefore be searchable before its description has been indexed. To keep the persistent index bounded, descriptions are truncated to 4,000 Unicode characters and the token index stores at most 64 distinct tokens per project; metadata search therefore covers indexed excerpts and summaries, not full unbounded descriptions.

The search response and UI report two distinct states: name-catalogue coverage and metadata coverage. Metadata searches apply only to projects whose metadata is marked indexed. A fresh installation shows an initialization message until the first project listing has completed. Existing persisted data is loaded immediately after restart while background refresh proceeds.

The upstream PyPI Simple API does not provide a global description-search endpoint. Search therefore runs locally over discovered names and the metadata subset stored by this service; it does not claim that all PyPI descriptions have been indexed.

## Cache and refresh configuration

The `pypi` section in `gateway/docker/gocache.yaml` controls the native service:

| Setting | Purpose | Default |
| --- | --- | --- |
| `prefix` | Public pip mount | `/root/pypi/` |
| `search_prefix` | Legacy search mount | `/devpi/` |
| `upstream_index_url` | PEP 691 Simple API origin | `https://pypi.org/simple/` |
| `metadata_url` | PyPI project JSON origin | `https://pypi.org/pypi/` |
| `artifact_origin` | Artifact host allow-list | `https://files.pythonhosted.org` |
| `cache_dir` | Filesystem cache root | `/var/cache/gocache/pypi` |
| `search_index_file` | Persistent search snapshot | `cache_dir/search-index.json` |
| `max_cache_size` | Total cache size limit in bytes; omitted or 0 selects the 20 GiB default | `21474836480` |
| `max_artifact_size` | Maximum single artifact size in bytes | `8589934592` |
| `index_ttl` | Project-list and Simple metadata refresh | `5m` |
| `project_ttl` | Project metadata refresh | `15m` |
| `artifact_ttl` | Artifact retention | `8760h` |
| `upstream_timeout` | Per-request upstream timeout, including artifact streaming | `30m` |
| `search_refresh_interval` | Background index refresh | `6h` |
| `metadata_per_refresh` | Maximum metadata projects processed per refresh | `500` |
| `retries` | Retry attempts for transient upstream errors | `2` |

Index and project metadata use short TTLs; downloaded artifacts use long retention. Cache writes stream to temporary files, verify any advertised SHA256 digest, and atomically rename completed files into place. Concurrent requests for the same cache key are coalesced. A background collector removes least-recently-used cache entries when the configured size ceiling is exceeded.

Artifacts are served from disk with conditional response and range support. Index and metadata cache entries are revalidated with upstream ETag and Last-Modified validators where available. If upstream requests fail, an existing cached entry is served stale rather than making a previously downloaded package unavailable.

## Pacman cache configuration

The native Go handler preserves the public mirror layout:

```ini
Server = https://packages.example.test/pacman/repos/$arch/$repo/
```

The configured repository matrix is:

| Architecture | Repositories |
| --- | --- |
| `x86_64` | `core`, `extra`, `multilib` |
| `aarch64` | `core`, `extra` |

Mirror roots and repository-relative paths are configured in `gateway/docker/gocache.yaml`, not embedded in the Go handler. The default mirror order is `geo.mirror.pkgbuild.com` then `mirrors.kernel.org/archlinux` for x86_64, and `mirror.archlinuxarm.org` for aarch64. Configure additional mirrors by adding them to the architecture's ordered `mirrors` list.

| Setting | Purpose | Default |
| --- | --- | --- |
| `cache_dir` | Persistent object and metadata directory | `/var/cache/gocache/pacman` |
| `max_cache_size` | Maximum size of a single cached artifact and total cache ceiling | `107374182400` bytes |
| `metadata_ttl` | Repository database, file-list, `lastupdate`, and metadata-signature TTL | `5m` |
| `package_ttl` | Versioned package archive and detached package-signature TTL | `720h` |
| `gc_interval` | Expiry and size-limit collection interval | `30m` |
| `request_timeout` | Per-upstream request timeout | `1h` |
| `dial_timeout` | Upstream connection timeout | `10s` |
| `response_header_timeout` | Upstream response-header timeout | `30s` |
| `retries` | Retries per configured mirror | `2` |

Downloads stream to temporary files, are SHA-256 checked, and become visible only after an atomic commit. Same-object concurrent requests share one upstream fetch. ETag and Last-Modified revalidation is scoped to the mirror that supplied the cached bytes. Cached objects support conditional requests, HEAD, and byte ranges. Expired package archives can be served stale when mirrors are temporarily unavailable; repository metadata is revalidated using the shorter metadata TTL.

Artifacts larger than the configured cache limit bypass disk storage and stream directly from the upstream mirror. The collector removes expired objects and enforces the configured cache ceiling without deleting objects being fetched or revalidated.

## Existing clients

APT sources use the stable mirror-style route, with the mirror hostname explicitly configured in the gateway:

```text
deb https://packages.example.test/apt/deb.debian.org/debian stable main
```

Pacman mirror:

```ini
Server = https://packages.example.test/pacman/repos/$arch/$repo/
```

For OCI clients, use the gateway as a registry mirror for Docker Hub, or use upstream prefixes for other registries as documented in [OCI/README.md](OCI/README.md).

## APT mirror configuration

The native APT cache preserves the public URL layout `/apt/{mirror-host}/{repository-path}`. The hostname in the URL is an allowlist key; it is never used as an arbitrary proxy destination.

The bundled container configuration enables the service with an explicit mirror list:

```yaml
apt:
  enabled: true
  prefix: /apt/
  cache_dir: /var/cache/gocache/apt
  max_cache_size: 53687091200
  metadata_ttl: 5m
  index_ttl: 30m
  package_ttl: 8760h
  metadata_stale_if_error: 30m
  package_stale_if_error: 720h
  upstream_timeout: 30m
  dial_timeout: 10s
  max_retries: 2
  gc_interval: 15m
  mirrors:
    deb.debian.org:
      - https://deb.debian.org
    security.debian.org:
      - https://security.debian.org
    archive.ubuntu.com:
      - http://archive.ubuntu.com
    security.ubuntu.com:
      - http://security.ubuntu.com
```

A mirror key is the hostname clients put immediately after `/apt/`. Each value may be a single origin or an ordered list of failover origins. Origins must be absolute HTTP(S) origins without credentials, URL paths, query strings, or fragments. Loopback, private, link-local, and internal destinations are rejected both in configuration and at connection time; redirects are accepted only to configured origins.

Debian example:

```text
deb https://packages.example.test/apt/deb.debian.org/debian stable main contrib non-free-firmware
deb https://packages.example.test/apt/security.debian.org/debian-security stable-security main
```

Ubuntu example:

```text
deb https://packages.example.test/apt/archive.ubuntu.com/ubuntu noble main restricted universe multiverse
deb https://packages.example.test/apt/security.ubuntu.com/ubuntu noble-security main restricted universe multiverse
```

The Go cache streams cache-miss bytes to the client and a bounded temporary file concurrently. Only a complete HTTP 200 object is atomically published. Partial HTTP 206 responses are never treated as full cached objects. GET, HEAD, Range, ETag, Last-Modified, conditional revalidation, concurrent request coalescing, mirror failover, and byte-preserving repository metadata are supported. Responses with unsupported `Vary` behavior are passed through rather than shared across clients.

Metadata, package indexes, and immutable package artifacts have independent TTLs. By-hash paths are classified as indexes. When an origin is unavailable, stale copies may be used only within the configured stale-if-error window; responses requiring revalidation are not served stale. `max_cache_size` accounts for active staged bytes as well as completed objects, while periodic collection expires entries and evicts least-recently-used objects. The native readiness check is `/healthz/apt`.

## Game CDN cache (LanCache-inspired)

gocacher includes an optional native Go pull-through cache for game download CDNs, inspired by LanCache's `monolithic` behavior. It is disabled by default and does not change existing PyPI, Pacman, OCI, or APT behavior.

### Supported behavior

- **Allowlisted domains only.** The request host is matched against configured domain rules (`host` suffix; `*.example.com` = subdomains only). Unconfigured hosts are never proxied.
- **Two routing modes on the same port.**
  - *Transparent Host mode:* point a CDN hostname at the gateway (DNS override, like LanCache) and requests are routed by `Host` header.
  - *Prefix mode:* `GET /gamecdn/{cdn-host}/{path}` fetches `https://{cdn-host}/{path}` (or the configured upstream origin) through the cache.
- **Caching:** only complete upstream `200` responses are stored. Responses with `Vary`, `Set-Cookie`, `Cache-Control: no-store/private` are not stored. `Cache-Control: no-cache` / `max-age` / `s-maxage` / `Expires` are honored, capped by the configured TTL.
- **Range / HEAD:** cache fills download the full object once (single upstream GET). Client `Range` and `HEAD` requests are served locally from the cached object via standard content-range handling (including `206` / `416`).
- **Revalidation:** expired entries with `ETag` or `Last-Modified` are revalidated with `If-None-Match` / `If-Modified-Since`; `304` refreshes metadata without re-downloading the body.
- **Stale-if-error:** when an upstream fetch fails, an expired-but-within-`stale_if_error` object is served with `Warning: 110` and `X-Gocache-Cache: STALE`.
- **Concurrency:** identical cache keys are single-flighted (one upstream fetch, concurrent clients wait and then read from cache).
- **Cache key / isolation:** key = `sha256(namespace \0 path \0 normalized-query)` (query sorted; configured `strip_query_params` removed). By default `namespace` is the requested host, so domains are isolated and cannot collide or leak content across hosts. Set the same `cache_namespace` on domains only when you intentionally want cross-host reuse for identical bytes.
- **Redirects:** upstream `3xx` redirects are followed (up to 10 hops) and the final `200` is stored under the original request key; the original host remains the isolation boundary.
- **Invalidation:** `DELETE` with header `X-Gocache-Purge-Token: <token>` removes a cached entry. Purge is disabled unless `GOCACHE_GAMECDN_PURGE_TOKEN` is set.
- **Observability:** responses include `X-Gocache-Cache: HIT|MISS|REVALIDATED|STALE|BYPASS`. Readiness: `GET /healthz/gamecdn`.

### Configuration

```yaml
game_cdn:
  enabled: true
  prefix: /gamecdn/
  cache_dir: /var/cache/gocache/gamecdn
  max_cache_size: 107374182400      # total bytes (LRU eviction)
  max_object_size: 0                # 0 = unlimited per object
  ttl: 8760h                        # upper bound; origin Cache-Control/max-age is honored when shorter
  stale_if_error: 720h
  upstream_timeout: 30m
  dial_timeout: 10s
  max_retries: 2
  gc_interval: 15m
  query_mode: include               # include | exclude (per-domain override)
  # strip_query_params: [sig, Signature, token, expires]
  # allow_private_upstreams: false  # only for LAN mirrors/tests
  domains:
    - host: lancache.steamcontent.com
      # upstreams: [https://lancache.steamcontent.com]
      # cache_namespace: steam        # opt-in cross-host reuse (default: requested host)
      # query_mode: exclude           # per-domain override
      # ttl: 8760h
```

Docker: mount a persistent volume at `/var/cache/gocache/gamecdn` (already declared in `compose.yaml` / the image). Set `GOCACHE_GAMECDN_PURGE_TOKEN` only where authenticated purge is needed.

### Limitations / safety notes

- This is a generic HTTP pull-through cache, not a per-launcher protocol emulator. It does **not** claim compatibility with Steam or any specific CDN without real integration tests against that service.
- HTTPS content cannot be transparently cached on a single HTTP listener; use HTTP CDNs, the `/gamecdn/<host>/...` prefix over your gateway origin, or terminate TLS in front and route by Host as appropriate for your deployment.
- Default `query_mode: include` is safe for signed/query-varying URLs; it means differently-signed URLs cache separately. For CDNs that use unstable signature query params on otherwise-identical immutable objects, configure `strip_query_params` (or `query_mode: exclude` per domain) only when you are sure the remaining key identifies the same bytes.
- Upstream targets are validated as public DNS hosts by default (`allow_private_upstreams: false`) to avoid SSRF-style routing. Enable private upstreams only for trusted LAN mirrors.
- `404/410` responses evict stale entries and are not cached; `5xx/429` trigger retries then stale-if-error/failure.
- Cache format is local on-disk files (`objects/<sha256>.blob|.json`); changing key policy can orphan old entries until GC collects them.

### Migration from apt-cacher-ng

Remove the old `apt.backend`, `apt.strip_prefix`, and `apt-cacher-ng` cache volume settings. Configure `apt.enabled`, `apt.cache_dir`, TTLs, and explicit `apt.mirrors` as shown above. Existing client-visible `/apt/{mirror-host}/...` URLs remain unchanged. The new cache starts empty; the old apt-cacher-ng on-disk cache is not imported. Mount persistent storage at `/var/cache/gocache/apt`.

## Migration from devpi

The native service replaces `devpi-server` and `devpi-web` while retaining the client-facing routes `/root/pypi/+simple/` and `/devpi/+search`. The existing `GOCACHE_PYPI_OUTSIDE_URL` remains the public origin setting. The legacy `GOCACHE_DEVPI_OUTSIDE_URL` is still accepted for configuration compatibility, but no devpi backend is started.

The image no longer installs Python, creates a Python virtual environment, initializes a devpi data directory, includes the devpi Git submodule, or supervises devpi processes. The old `devpi-data` volume is no longer mounted; back up anything in that volume before upgrading if it contains data you still need. The new PyPI cache and search index are stored under `/var/cache/gocache/pypi`.

Features intentionally outside this replacement include private hosted indexes, user/group permissions, package uploads, stage inheritance and mirroring, and the wider devpi plugin ecosystem. The supported scope is a public PyPI pull-through mirror and local package search.

## Upstream code and build

APT, PyPI, and Pacman are native Go services built into the gateway. They do not require external daemons, Git submodules, Python, CGO, or separate package-cache build stages.

Build locally:

```sh
git clone https://github.com/2kfi/gocacher.git
cd gocacher
docker compose build
```

The gateway builds with `CGO_ENABLED=0`. CI checks Go formatting, OCI and gateway tests (including native APT, PyPI, and Pacman), race tests, vet, the production gateway build, and the final container image.

## OCI note

The in-tree Go implementation under `OCI/` is the HTTP OCI registry/cache used by `/v2/`. The separately supplied `OCI_puller.py` is a command-line exporter; it downloads an image from a registry and writes a Docker-loadable `.tar.gz` archive for later `docker load`. It is not a registry daemon and is not started as a background service in the AIO container.


## Exporting and importing cache archives

The current Compose service/container name and bundled archive CLI still use the legacy identifier `gocahcer` in the repository. This branding update leaves those operational names unchanged so existing deployment commands keep working; changing them should be handled as a separate compatibility migration.

The image includes the `gocahcer` CLI alongside the gateway. It can export any combination of the four persistent cache backends: OCI, APT, Pacman, and pip/PyPI. With no component names, all four are exported. PyPI's search-index file is included when it is stored inside the configured PyPI cache directory (the default configuration does this).

Create a gzip-compressed archive:

```sh
docker compose exec gocahcer gocahcer export -o /exports/cache.tar.gz
```

Create a plain tar archive without gzip compression:

```sh
docker compose exec gocahcer gocahcer export -o /exports/cache.tar --no-gz
```

Select only the components you need by appending their names:

```sh
docker compose exec gocahcer gocahcer export -o /exports/oci-and-pip.tar.gz oci pip
docker compose exec gocahcer gocahcer export -o /exports/apt-only.tar --no-gz apt
```

Copy an archive out of the source server:

```sh
docker cp gocahcer:/exports/cache.tar.gz ./cache.tar.gz
```

On the destination server, stop the gateway and run the importer against the same persistent cache volumes. The one-off container can read the archive from a bind mount:

```sh
docker compose stop gocahcer
docker compose run --rm --no-deps \
  -v "$PWD/cache.tar.gz:/tmp/cache.tar.gz:ro" \
  --entrypoint /usr/local/bin/gocahcer \
  gocahcer import /tmp/cache.tar.gz
docker compose start gocahcer
```

The importer auto-detects gzip-compressed and plain tar files, so the same command accepts both `.tar` and `.tar.gz`. It validates the archive manifest and every file's SHA-256 before replacing cache files, rejects unsafe paths and non-regular tar entries, and atomically replaces each imported file. Import merges files into the destination; files absent from the archive are not deleted. Stop the gateway during import so in-memory OCI repository indexes cannot race with imported files. Use `-config <PATH>` before the file path when running the CLI with a non-default unified config.

## Package and dependency prefetch API

The gateway exposes `POST /api/v1/cache/prefetch`. It uses the configured OCI htpasswd credentials and calls the same in-process cache handlers used by normal clients. Requests cannot select arbitrary upstream URLs; mirror destinations are taken from operator configuration. Dependency traversal is enabled by default and can be disabled with `"dependencies": false`. Each request may contain at most 100 package/image names.

Use `curl --user "$GOCACHE_USER"` so curl prompts for the password instead of putting it in shell history. Set `GOCACHE_URL` to the gateway origin.

APT example:

```sh
curl --fail-with-body --user "$GOCACHE_USER" \
  -H 'Content-Type: application/json' \
  -d '{"ecosystem":"apt","packages":["curl"],"mirror":"deb.debian.org","repository_path":"debian","suite":"trixie","components":["main"],"architecture":"amd64"}' \
  "$GOCACHE_URL/api/v1/cache/prefetch"
```

Pacman example:

```sh
curl --fail-with-body --user "$GOCACHE_USER" \
  -H 'Content-Type: application/json' \
  -d '{"ecosystem":"pacman","packages":["bash"],"architecture":"x86_64","repositories":["core","extra"]}' \
  "$GOCACHE_URL/api/v1/cache/prefetch"
```

pip/PyPI example. `platform` is an optional wheel-tag hint; the resolver prefers a universal wheel, then a matching wheel, then a source archive:

```sh
curl --fail-with-body --user "$GOCACHE_USER" \
  -H 'Content-Type: application/json' \
  -d '{"ecosystem":"pip","packages":["requests"],"platform":"manylinux_2_17_x86_64"}' \
  "$GOCACHE_URL/api/v1/cache/prefetch"
```

OCI example. Set `platform` to restrict a multi-platform image index; if omitted, all platform manifests in the index are traversed:

```sh
curl --fail-with-body --user "$GOCACHE_USER" \
  -H 'Content-Type: application/json' \
  -d '{"ecosystem":"oci","packages":["docker.io/library/alpine:latest"],"platform":"linux/amd64"}' \
  "$GOCACHE_URL/api/v1/cache/prefetch"
```

Supported `ecosystem` values are `apt`, `pacman`, `pip`, and `oci`. APT follows `Pre-Depends` and `Depends` using the selected suite/components and chooses the first alternative present in the selected indexes. Pacman reads each selected repository database and follows dependencies and declared virtual `provides` across the selected repositories. pip follows PyPI `Requires-Dist` metadata; environment markers and extras are not evaluated for a target Python environment, so it may include projects that a particular host would not need. OCI resolves manifests and prefetches image config/layer blobs. This API warms the cache; it does not install packages or act as a full system package-version solver.

A successful response contains `resolved`, `objects_fetched`, and `bytes_fetched`. `bytes_fetched` measures bytes returned by the cache handlers, and therefore includes both cache hits and upstream misses. Unavailable transitive dependencies are listed in `unresolved_dependencies`; failures return an error and any `partial_result` collected before the failure.
