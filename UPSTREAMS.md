# Upstream components

| Component | Source | Integration |
| --- | --- | --- |
| Native Pacman repository cache | Go implementation in `gateway/internal/pacman/` | Built into the unified gateway; no Pacoloco process or submodule |
| devpi-server + devpi-web | https://github.com/devpi/devpi | One Git submodule at `deps/devpi`; installed from `server/` and `web/` |
| apt-cacher-ng | https://salsa.debian.org/blade/apt-cacher-ng | Installed from Debian's maintained binary package; Debian's source VCS is Salsa |
| Custom OCI registry/cache | `OCI/` in this repository | Built into the unified Go gateway |
| Uploaded OCI image exporter | `OCI_puller.py` supplied separately | CLI archive exporter, not a network service |

The Pacman implementation has no external source checkout or runtime dependency. The remaining upstream components are kept separate and are updated by their distribution package manager or Git submodule tooling.
