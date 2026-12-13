# Upstream components

| Component | Source | Integration |
| --- | --- | --- |
| Native Pacman repository cache | `gateway/internal/pacman/` in this repository | In-process Go implementation; no external daemon or submodule |
| Native PyPI mirror and search | `gateway/internal/pypi/` in this repository | In-process Go implementation; no Python runtime |
| apt-cacher-ng | https://salsa.debian.org/blade/apt-cacher-ng | Installed from Debian's maintained binary package |
| Custom OCI registry/cache | `OCI/` in this repository | Built into the unified Go gateway |
| Uploaded OCI image exporter | `OCI_puller.py` supplied separately | CLI archive exporter, not a network service |

The AIO image has no Git submodule dependencies. The native package-cache implementations are built into the CGO-disabled Go gateway; apt-cacher-ng is installed from Debian.
