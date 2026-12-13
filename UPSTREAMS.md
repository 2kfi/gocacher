# Upstream components

| Component | Source | Integration |
| --- | --- | --- |
| Native APT cache | `gateway/internal/aptcache/` | Pure Go pull-through cache inside `gocache`; explicit mirror allowlist and disk-backed objects |
| Native PyPI mirror and search | `gateway/internal/pypi/` | Pure Go PEP 503/691 mirror, artifact cache, and local search index |
| Pacoloco | https://github.com/anatol/pacoloco | Git submodule at `deps/pacoloco`; built from its pinned checkout |
| Custom OCI registry/cache | `OCI/` in this repository | Built into the unified Go gateway |
| Uploaded OCI image exporter | `OCI_puller.py` supplied separately | CLI archive exporter, not a network service |

The APT and PyPI services are part of the Go gateway binary. They do not launch apt-cacher-ng, devpi, or other package-cache daemons. Pacoloco remains a separate upstream service in this integration.
