| Native APT cache | `gateway/internal/aptcache/` in this repository | In-process Go pull-through cache; explicit mirror allowlist and disk-backed objects |
| Native Pacman repository cache | `gateway/internal/pacman/` in this repository | In-process Go implementation; no external daemon or submodule |
| Native PyPI mirror and search | `gateway/internal/pypi/` in this repository | In-process Go PEP 503/691 mirror, artifact cache, and local search index |
| Custom OCI registry/cache | `OCI/` in this repository | Built into the unified Go gateway |
| Uploaded OCI image exporter | `OCI_puller.py` supplied separately | CLI archive exporter, not a network service |

The APT, Pacman, and PyPI services are part of the CGO-disabled Go gateway binary. They do not launch apt-cacher-ng, Pacoloco, devpi, or other package-cache daemons. The AIO image has no package-cache Git submodule dependencies; the OCI exporter remains a separate CLI tool.
